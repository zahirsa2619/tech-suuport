package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const databankFile = "databank.json"
const ticketsFile = "tickets.json"

type Choice struct {
	Label    string   `json:"label"`
	Next     string   `json:"next"`
	Note     string   `json:"note,omitempty"`
	Commands []string `json:"commands,omitempty"`
}

type TreeNode struct {
	Step           string   `json:"step"`
	Prompt         string   `json:"prompt,omitempty"`
	Instruction    string   `json:"instruction,omitempty"`
	Yes            string   `json:"yes,omitempty"`
	No             string   `json:"no,omitempty"`
	Choices        []Choice `json:"choices,omitempty"`
	Action         string   `json:"action,omitempty"`
	Next           string   `json:"next,omitempty"`
	IsEnd          bool     `json:"is_end,omitempty"`
	Commands       []string `json:"commands,omitempty"`
	ExpectedOutput string   `json:"expected_output,omitempty"`
	Note           string   `json:"note,omitempty"`
}

type Tree struct {
	ID             string              `json:"id"`
	Category       string              `json:"category"`
	Symptom        string              `json:"symptom"`
	Severity       string              `json:"severity,omitempty"`
	Keywords       []string            `json:"keywords"`
	Step1Intake    []string            `json:"step1_intake"`
	StartNode      string              `json:"start_node"`
	Nodes          map[string]TreeNode `json:"nodes"`
	Commands       []string            `json:"commands,omitempty"`
	ExpectedOutput string              `json:"expected_output,omitempty"`
	Tags           []string            `json:"tags,omitempty"`
}

type Ticket struct {
	ID         string   `json:"id"`
	Timestamp  string   `json:"timestamp"`
	TreeID     string   `json:"tree_id"`
	Symptom    string   `json:"symptom"`
	Operator   string   `json:"operator"`
	Notes      string   `json:"notes"`
	Resolution string   `json:"resolution,omitempty"`
	AuditTrail []string `json:"audit_trail"`
}

const backupDir = "backups"
const maxBackups = 10

type ticketStore struct {
	mu      sync.RWMutex
	path    string
	tickets []Ticket
}

func newTicketStore(path string) *ticketStore {
	s := &ticketStore{path: path}
	s.load()
	return s
}

func (s *ticketStore) load() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("ticket store read error: %v", err)
		}
		s.tickets = []Ticket{}
		return
	}
	if err := json.Unmarshal(data, &s.tickets); err != nil {
		log.Printf("ticket store parse error (starting empty): %v", err)
		s.tickets = []Ticket{}
	}
	if s.tickets == nil {
		s.tickets = []Ticket{}
	}
}

func (s *ticketStore) add(t Ticket) (Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.ID == "" {
		t.ID = fmt.Sprintf("TKT-%d", time.Now().UnixNano())
	}
	t.Timestamp = time.Now().UTC().Format(time.RFC3339)
	s.tickets = append(s.tickets, t)
	if err := s.flushLocked(); err != nil {
		// roll back on failure so we don't report a save that failed
		s.tickets = s.tickets[:len(s.tickets)-1]
		return Ticket{}, err
	}
	return t, nil
}

func (s *ticketStore) flushLocked() error {
	data, err := json.MarshalIndent(s.tickets, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.path, data)
}

func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.tmp", filepath.Base(path)))
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *ticketStore) all() []Ticket {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Ticket, len(s.tickets))
	copy(out, s.tickets)
	return out
}

var dbMu sync.RWMutex

// validateTree checks structural integrity of a single decision tree and
// that every node is reachable from the start node, ending in a DONE node.
func validateTree(t Tree) []string {
	var errs []string
	if t.ID == "" {
		errs = append(errs, "tree.id is required")
	}
	if t.Category == "" {
		errs = append(errs, "tree.category is required")
	}
	if t.Symptom == "" {
		errs = append(errs, "tree.symptom is required")
	}
	if t.StartNode == "" {
		errs = append(errs, "tree.start_node is required")
	}
	if len(t.Nodes) == 0 {
		errs = append(errs, "tree.nodes is empty")
		return errs
	}
	if _, ok := t.Nodes[t.StartNode]; !ok {
		errs = append(errs, fmt.Sprintf("start_node %q does not exist in nodes", t.StartNode))
		return errs
	}
	for key, n := range t.Nodes {
		if n.Prompt != "" && n.Action != "" {
			errs = append(errs, fmt.Sprintf("node %q: cannot be both a question and an action", key))
		}
		switch {
		case n.Prompt != "" && len(n.Choices) > 0:
			if n.Yes != "" || n.No != "" {
				errs = append(errs, fmt.Sprintf("node %q: multi-option question should use 'choices', not yes/no", key))
			}
			if n.Instruction == "" {
				errs = append(errs, fmt.Sprintf("node %q: question should include an instruction", key))
			}
			if len(n.Choices) < 2 {
				errs = append(errs, fmt.Sprintf("node %q: choices must contain at least 2 options", key))
			}
			for _, c := range n.Choices {
				if c.Label == "" {
					errs = append(errs, fmt.Sprintf("node %q: a choice is missing a label", key))
				}
				if c.Next == "" {
					errs = append(errs, fmt.Sprintf("node %q: choice %q is missing a 'next' target", key, c.Label))
					continue
				}
				if _, ok := t.Nodes[c.Next]; !ok {
					errs = append(errs, fmt.Sprintf("node %q: choice %q points to missing node %q", key, c.Label, c.Next))
				}
			}
		case n.Prompt != "":
			if n.Yes == "" || n.No == "" {
				errs = append(errs, fmt.Sprintf("node %q: question is missing 'yes' or 'no' target", key))
			}
			if n.Instruction == "" {
				errs = append(errs, fmt.Sprintf("node %q: question should include an instruction", key))
			}
			if _, ok := t.Nodes[n.Yes]; !ok {
				errs = append(errs, fmt.Sprintf("node %q: 'yes' points to missing node %q", key, n.Yes))
			}
			if _, ok := t.Nodes[n.No]; !ok {
				errs = append(errs, fmt.Sprintf("node %q: 'no' points to missing node %q", key, n.No))
			}
		case n.Action != "":
			if !n.IsEnd && n.Next == "" {
				errs = append(errs, fmt.Sprintf("node %q: action is not an end and is missing 'next'", key))
			}
			if n.IsEnd && n.Next != "" {
				errs = append(errs, fmt.Sprintf("node %q: end node should not have a 'next'", key))
			}
			if !n.IsEnd && n.Next != "" {
				if _, ok := t.Nodes[n.Next]; !ok {
					errs = append(errs, fmt.Sprintf("node %q: 'next' points to missing node %q", key, n.Next))
				}
			}
		case !n.IsEnd:
			errs = append(errs, fmt.Sprintf("node %q: empty node with no prompt or action", key))
		}
	}
	// reachability check: every node must be reachable from start
	seen := map[string]bool{}
	queue := []string{t.StartNode}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if seen[k] {
			continue
		}
		seen[k] = true
		n := t.Nodes[k]
		if n.Yes != "" {
			queue = append(queue, n.Yes)
		}
		if n.No != "" {
			queue = append(queue, n.No)
		}
		if n.Next != "" {
			queue = append(queue, n.Next)
		}
		for _, c := range n.Choices {
			if c.Next != "" {
				queue = append(queue, c.Next)
			}
		}
	}
	if len(seen) != len(t.Nodes) {
		for k := range t.Nodes {
			if !seen[k] {
				errs = append(errs, fmt.Sprintf("node %q is not reachable from start_node", k))
			}
		}
	}
	return errs
}

func handleGetDatabank(w http.ResponseWriter, r *http.Request) {
	dbMu.RLock()
	defer dbMu.RUnlock()
	data, err := os.ReadFile(databankFile)
	if err != nil {
		http.Error(w, "databank.json not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// backUpFile copies the current contents of path into backupDir with a
// timestamped filename, then prunes old backups down to maxBackups.
func backUpFile(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		// nothing to back up yet (e.g. first write); not fatal
		if !os.IsNotExist(err) {
			log.Printf("backup read error: %v", err)
		}
		return
	}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		log.Printf("backup mkdir error: %v", err)
		return
	}
	ts := time.Now().UTC().Format("20060102T150405.000000000Z")
	dest := filepath.Join(backupDir, fmt.Sprintf("databank-%s.json", ts))
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		log.Printf("backup write error: %v", err)
		return
	}
	entries, err := filepath.Glob(filepath.Join(backupDir, "databank-*.json"))
	if err != nil {
		log.Printf("backup glob error: %v", err)
		return
	}
	sort.Strings(entries)
	if len(entries) > maxBackups {
		for _, old := range entries[:len(entries)-maxBackups] {
			_ = os.Remove(old)
		}
	}
}

func handlePostDatabank(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var trees []Tree
	if err := json.NewDecoder(r.Body).Decode(&trees); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(trees) == 0 {
		http.Error(w, "databank must contain at least one tree", http.StatusBadRequest)
		return
	}
	ids := map[string]bool{}
	var allErrs []string
	for _, t := range trees {
		if ids[t.ID] {
			allErrs = append(allErrs, fmt.Sprintf("duplicate tree id %q", t.ID))
		}
		ids[t.ID] = true
		for _, e := range validateTree(t) {
			allErrs = append(allErrs, t.ID+": "+e)
		}
	}
	if len(allErrs) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":     false,
			"errors": allErrs,
		})
		return
	}
	data, err := json.MarshalIndent(trees, "", "  ")
	if err != nil {
		http.Error(w, "marshal error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	dbMu.Lock()
	defer dbMu.Unlock()
	backUpFile(databankFile)
	if err := atomicWrite(databankFile, data); err != nil {
		http.Error(w, "failed to write databank.json: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":    true,
		"count": len(trees),
		"trees": trees,
	})
}

func handleGetTickets(store *ticketStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := strings.ToLower(r.URL.Query().Get("q"))
		list := store.all()
		// newest first
		sort.SliceStable(list, func(i, j int) bool { return list[i].Timestamp > list[j].Timestamp })
		if q != "" {
			var filtered []Ticket
			for _, t := range list {
				if strings.Contains(strings.ToLower(t.Symptom), q) ||
					strings.Contains(strings.ToLower(t.TreeID), q) ||
					strings.Contains(strings.ToLower(t.Operator), q) ||
					strings.Contains(strings.ToLower(t.Notes), q) ||
					strings.Contains(strings.ToLower(t.Resolution), q) ||
					strings.Contains(strings.ToLower(t.ID), q) {
					filtered = append(filtered, t)
				}
			}
			list = filtered
		}
		if list == nil {
			list = []Ticket{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	}
}

func handlePostTicket(store *ticketStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var t Ticket
		if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if t.TreeID == "" || t.Symptom == "" {
			http.Error(w, "tree_id and symptom are required", http.StatusBadRequest)
			return
		}
		saved, err := store.add(t)
		if err != nil {
			http.Error(w, "failed to persist ticket: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(saved)
	}
}

func handleExportTickets(store *ticketStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		list := store.all()
		sort.SliceStable(list, func(i, j int) bool { return list[i].Timestamp > list[j].Timestamp })

		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=tickets.csv")
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"id", "timestamp", "tree_id", "symptom", "operator", "notes", "resolution"})
		for _, t := range list {
			row := []string{t.ID, t.Timestamp, t.TreeID, t.Symptom, t.Operator, t.Notes, t.Resolution}
			if err := cw.Write(row); err != nil {
				return
			}
		}
		cw.Flush()
	}
}

const htmlUI = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<title>Offline IT Troubleshooter (CompTIA Tech+)</title>
<style>
  body { font-family: system-ui, -apple-system, sans-serif; background: #0f172a; color: #f8fafc; margin: 0; padding: 2rem; }
  .container { max-width: 1000px; margin: auto; }
  h1 { color: #38bdf8; margin-bottom: 0.25rem; }
  .subtitle { color: #94a3b8; margin-bottom: 1.5rem; }
  .tabs { display: flex; gap: 10px; margin-bottom: 1.5rem; border-bottom: 1px solid #334155; padding-bottom: 0.75rem; }
  .tab { padding: 10px 20px; background: #1e293b; color: #cbd5e1; border: 1px solid #334155; border-radius: 7px; cursor: pointer; font-weight: bold; }
  .tab.active { background: #38bdf8; color: #0f172a; border-color: #38bdf8; }
  input[type="text"], textarea, select { width: 100%; padding: 12px; font-size: 0.95rem; border-radius: 8px; border: 1px solid #334155; background: #1e293b; color: #fff; box-sizing: border-box; margin-bottom: 0.9rem; font-family: inherit; }
  textarea { font-family: monospace; }
  .card { background: #1e293b; border: 1px solid #334155; border-radius: 10px; padding: 1.5rem; margin-bottom: 1rem; }
  .tree-item { cursor: pointer; transition: 0.15s; }
  .tree-item:hover { border-color: #38bdf8; background: #263349; }
  .badge { display: inline-block; background: #0284c7; color: #fff; font-size: 0.75rem; padding: 3px 8px; border-radius: 4px; font-weight: bold; margin-bottom: 0.5rem; }
  .badge-success { background: #10b981; color: #064e3b; }
  .badge-p1 { background: #ef4444; color: #fff; }
  .badge-p2 { background: #f59e0b; color: #0f172a; }
  .badge-p3 { background: #38bdf8; color: #0f172a; }
  .badge-p4 { background: #64748b; color: #fff; }
  .badge-sev { margin-right: 6px; }
  .pills { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 1rem; }
  .pill { padding: 7px 14px; background: #1e293b; color: #cbd5e1; border: 1px solid #334155; border-radius: 20px; cursor: pointer; font-size: 0.85rem; user-select: none; }
  .pill.active { background: #38bdf8; color: #0f172a; border-color: #38bdf8; }
  .copy-btn { background: #0ea5e9; color: #fff; border: none; border-radius: 4px; padding: 4px 10px; font-size: 0.75rem; cursor: pointer; margin-left: 8px; }
  .copy-btn:hover { background: #0284c7; }
  .cmd-block { background: #0f172a; border: 1px solid #334155; border-left: 4px solid #10b981; border-radius: 6px; padding: 10px 12px; margin: 0.4rem 0; font-family: monospace; display: flex; align-items: center; justify-content: space-between; gap: 10px; word-break: break-all; }
  .expected { color: #a5f3fc; font-size: 0.85rem; }
  .choice-btn { display:block; width:100%; text-align:left; background:#1e293b; color:#f8fafc; border:1px solid #334155; border-radius:8px; padding:12px 14px; margin:0.45rem 0; cursor:pointer; font-size:0.95rem; }
  .choice-btn:hover { border-color:#38bdf8; background:#263349; }
  .step-back { position: sticky; top: 12px; float: right; }
  .quick-nav { display:flex; gap:8px; flex-wrap:wrap; margin-bottom:1rem; }
  .quick-nav button { background:#1e293b; color:#e2e8f0; border:1px solid #334155; }
  .quick-nav button.active { background:#38bdf8; color:#0f172a; }
  table.ref { width:100%; border-collapse:collapse; margin-bottom:1rem; }
  table.ref th, table.ref td { text-align:left; border:1px solid #334155; padding:7px 10px; font-size:0.88rem; }
  table.ref th { background:#1e293b; color:#7dd3fc; }
  table.ref tr:nth-child(even) td { background:#16213a; }
  .calcio { display:flex; gap:12px; align-items:flex-end; flex-wrap:wrap; }
  .step-label { color: #38bdf8; font-weight: bold; font-size: 0.9rem; text-transform: uppercase; letter-spacing: 0.05em; }
  .instruction { background: #0f172a; padding: 12px; border-left: 4px solid #38bdf8; margin: 1rem 0; color: #cbd5e1; font-family: monospace; white-space: pre-wrap; }
  button { padding: 12px 24px; font-size: 1rem; font-weight: bold; border: none; border-radius: 6px; cursor: pointer; margin-right: 10px; }
  button:disabled { opacity: 0.5; cursor: not-allowed; }
  .btn-yes { background: #10b981; color: #064e3b; }
  .btn-no { background: #ef4444; color: #fff; }
  .btn-next { background: #38bdf8; color: #0f172a; }
  .btn-reset { background: #475569; color: #fff; }
  .btn-danger { background: #ef4444; color: #fff; }
  .btn-small { padding: 6px 12px; font-size: 0.85rem; }
  textarea.log { width: 100%; height: 220px; background: #0f172a; color: #10b981; border: 1px solid #334155; border-radius: 6px; padding: 10px; font-family: monospace; margin-top: 1rem; box-sizing: border-box; }
  ul { padding-left: 1.2rem; line-height: 1.6; }
  .ticket { cursor: pointer; }
  .ticket:hover { border-color: #38bdf8; }
  .muted { color: #94a3b8; font-size: 0.85rem; }
  .node-box { border: 1px solid #334155; background: #0f172a; border-radius: 8px; padding: 1rem; margin-bottom: 0.9rem; }
  .node-type { display: inline-block; font-size: 0.7rem; font-weight: bold; padding: 2px 8px; border-radius: 4px; margin-bottom: 0.5rem; }
  .t-question { background: #8b5cf6; color: #fff; }
  .t-action { background: #f59e0b; color: #0f172a; }
  .t-end { background: #10b981; color: #064e3b; }
  .row { display: flex; gap: 10px; }
  .row > div { flex: 1; }
  .hidden { display: none; }
  .toast { position: fixed; bottom: 20px; right: 20px; background: #1e293b; border: 1px solid #38bdf8; color: #f8fafc; padding: 14px 20px; border-radius: 8px; z-index: 100; font-weight: bold; }
  .err { color: #fca5a5; }
  pre.trail { background: #0f172a; color: #cbd5e1; padding: 12px; border-radius: 6px; font-size: 0.85rem; white-space: pre-wrap; max-height: 300px; overflow: auto; }
</style>
</head>
<body>
<div class="container">
  <h1>Offline IT Troubleshooter</h1>
  <div class="subtitle">CompTIA Tech+ 6-Step Guided Diagnostic Console</div>

  <div class="tabs">
    <div class="tab active" id="tab-triage" onclick="showTab('triage')">Triage</div>
    <div class="tab" id="tab-history" onclick="showTab('history')">Ticket History</div>
    <div class="tab" id="tab-editor" onclick="showTab('editor')">Tree Editor</div>
    <div class="tab" id="tab-quickref" onclick="showTab('quickref')">IT Quick Reference</div>
  </div>

  <div id="app"></div>
  <div id="toast" class="toast hidden"></div>
</div>

<script>
let databank = [];
let tickets = [];
let currentTree = null;
let currentNodeKey = null;
let auditLog = [];
let navStack = []; // node key history for step-back (undo)
let activeCategory = 'All';
let operatorName = localStorage.getItem('operator') || '';
let editorState = null; // { index, tree, isNew }

const STEP_OPTIONS = [
  'Step 1: Intake',
  'Step 2 & 3: Theory & Test',
  'Step 2 & 3: Theory & Test (Obvious)',
  'Step 3: Escalate',
  'Step 4: Plan & Implement',
  'Step 5: Verify & Prevent',
  'Step 6: Document Findings'
];

async function init() {
  const res = await fetch('/api/databank');
  databank = await res.json();
  renderHome('');
}
init();

function showTab(tab) {
  ['triage','history','editor','quickref'].forEach(t => {
    document.getElementById('tab-'+t).classList.toggle('active', t === tab);
  });
  if (tab === 'triage') renderHome('');
  else if (tab === 'history') renderHistory('');
  else if (tab === 'editor') renderEditorList();
  else if (tab === 'quickref') renderQuickRef('ports');
}

function toast(msg, isErr) {
  const el = document.getElementById('toast');
  el.textContent = msg;
  el.className = 'toast' + (isErr ? ' err' : '');
  clearTimeout(el._t);
  el._t = setTimeout(() => el.classList.add('hidden'), 3500);
}

function esc(s) {
  return String(s == null ? '' : s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
}

function severityBadge(sev) {
  const s = (sev||'').toUpperCase();
  const cls = s.indexOf('P1') === 0 ? 'badge-p1' : (s.indexOf('P2') === 0 ? 'badge-p2' : (s.indexOf('P4') === 0 ? 'badge-p4' : 'badge-p3'));
  return '<span class="badge badge-sev ' + cls + '">' + esc(sev || 'Normal') + '</span>';
}

function copyCmd(cmd) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(cmd).then(() => toast('Command copied.')).catch(() => fallbackCopy(cmd));
  } else fallbackCopy(cmd);
}
function fallbackCopy(cmd) {
  const ta = document.createElement('textarea');
  ta.value = cmd; document.body.appendChild(ta); ta.select();
  try { document.execCommand('copy'); toast('Command copied.'); } catch(e) { toast('Copy failed', true); }
  document.body.removeChild(ta);
}
function renderCommands(cmds) {
  if (!cmds || !cmds.length) return '';
  return cmds.map(c => '<div class="cmd-block"><span>' + esc(c) + '</span><button class="copy-btn" onclick="copyCmd(\'' + esc(c).replace(/'/g,"\\'") + '\')">Copy</button></div>').join('');
}
function highlight(s) {
  return '<mark>' + esc(s) + '</mark>';
}

function categories() {
  const m = {};
  databank.forEach(t => m[t.category] = (m[t.category]||0)+1);
  return m;
}

/* ---------------- TRIAGE ---------------- */
function renderHome(filter) {
  currentTree = null;
  auditLog = [];
  navStack = [];
  const q = (filter||'').toLowerCase().trim();
  const cats = categories();
  let pills = '<div class="pills">' +
              '<span class="pill' + (activeCategory === 'All' ? ' active' : '') + '" onclick="activeCategory=\'All\';renderHome(\'' + esc(filter) + '\')">All (' + databank.length + ')</span>';
  Object.keys(cats).sort().forEach(c => {
    pills += '<span class="pill' + (activeCategory === c ? ' active' : '') + '" onclick="activeCategory=\'' + esc(c) + '\';renderHome(\'' + esc(filter) + '\')">' + esc(c) + ' (' + cats[c] + ')</span>';
  });
  pills += '</div>';

  let pool = databank;
  if (activeCategory !== 'All') pool = pool.filter(t => t.category === activeCategory);

  // relevance scoring
  let scored = pool.map(t => {
    let score = 0;
    const hay = (t.symptom + ' ' + t.category + ' ' + (t.keywords||[]).join(' ') + ' ' + (t.tags||[]).join(' ')).toLowerCase();
    if (q) {
      if (t.symptom.toLowerCase().includes(q)) score += 40;
      if ((t.keywords||[]).some(k => k.toLowerCase().includes(q))) score += 25;
      if ((t.tags||[]).some(k => k.toLowerCase().includes(q))) score += 20;
      if (t.category.toLowerCase().includes(q)) score += 15;
      // exact token match on symptom keywords
      const tokens = q.split(/\s+/);
      tokens.forEach(tk => { if (hay.includes(tk)) score += 10; });
    }
    return { t, score };
  });
  if (q) scored.sort((a,b) => b.score - a.score);
  const filtered = scored.map(x => x.t);

  let html = '<input type="text" placeholder="Describe user problem (e.g. no wifi, dead pc, black screen)..." oninput="renderHome(this.value)" value="' + esc(filter) + '" autofocus>';
  html += pills;
  filtered.forEach(t => {
    html += '<div class="card tree-item" onclick="startTree(\'' + t.id + '\')">' +
            severityBadge(t.severity) +
            '<span class="badge">' + esc(t.category) + ' (' + esc(t.id) + ')</span>' +
            '<h3 style="margin:0.25rem 0 0 0;">' + esc(t.symptom) + '</h3></div>';
  });
  if (!filtered.length) html += '<div class="card muted">No matching trees.</div>';
  document.getElementById('app').innerHTML = html;
}

function startTree(id) {
  currentTree = databank.find(t => t.id === id);
  currentNodeKey = null;
  navStack = [];
  auditLog = ['[' + new Date().toLocaleString() + '] ISSUE STARTED: ' + currentTree.symptom + ' (' + currentTree.id + ')'];
  let intakeHtml = currentTree.step1_intake.map(i => '<li>' + esc(i) + '</li>').join('');
  let treeCmds = currentTree.commands && currentTree.commands.length ? renderCommands(currentTree.commands) : '';
  document.getElementById('app').innerHTML =
    '<div class="card">' +
    '<div class="step-label">Step 1: Identify the Problem & Safety Check</div>' +
    severityBadge(currentTree.severity) +
    '<span class="badge">' + esc(currentTree.category) + ' (' + esc(currentTree.id) + ')</span>' +
    '<h2>' + esc(currentTree.symptom) + '</h2>' +
    '<ul>' + intakeHtml + '</ul>' +
    (treeCmds ? '<div class="step-label">Common Diagnostics</div>' + treeCmds : '') +
    '<div class="row">' +
    '  <div><input type="text" id="opname" placeholder="Your name (operator)" value="' + esc(operatorName) + '" oninput="operatorName=this.value; localStorage.setItem(\'operator\', this.value);"></div>' +
    '  <div><input type="text" id="opnotes" placeholder="Operator notes (add context here...)" value=""></div>' +
    '</div>' +
    '<button class="btn-next" onclick="beginNodes()">Confirm Intake & Start Diagnosis &rarr;</button>' +
    '<button class="btn-reset" onclick="showTab(\'triage\')">Cancel</button>' +
    '</div>';
}

function currentNotes() {
  const el = document.getElementById('opnotes');
  return el ? el.value : '';
}

function beginNodes() {
  auditLog.push('[Step 1] Intake questions & data safety verified.');
  if (operatorName) auditLog.push('[Step 1] Operator: ' + operatorName);
  if (currentNotes()) auditLog.push('[Step 1] Operator notes: ' + currentNotes());
  goToNode(currentTree.start_node);
}

function stepBack() {
  if (!navStack.length) return;
  const prev = navStack.pop();
  auditLog.pop(); // undo the logged transition into this node
  goToNode(prev, true);
}

function goToNode(key, fromBack) {
  if (currentNodeKey && !fromBack) navStack.push(currentNodeKey);
  currentNodeKey = key;
  const node = currentTree.nodes[key];
  const cmds = renderCommands(node.commands);
  let html = '<div class="card"><div class="step-label">' + esc(node.step) + '</div>' +
             (navStack.length ? '<button class="btn-small btn-reset step-back" onclick="stepBack()">&larr; Back</button>' : '');

  if (node.prompt) {
    html += '<h2>' + esc(node.prompt) + '</h2>';
    if (node.instruction) html += '<div class="instruction">' + esc(node.instruction) + '</div>';
    if (node.expected_output) html += '<div class="expected">Expected result: ' + esc(node.expected_output) + '</div>';
    html += cmds;
    if (node.choices && node.choices.length) {
      node.choices.forEach((c, i) => {
        html += '<button class="choice-btn" onclick="answer(\'' + esc(c.label).replace(/'/g,"\\'") + '\', \'' + c.next + '\')">&#9654; ' + esc(c.label) +
                (c.note ? '<div class="muted" style="font-size:0.8rem">' + esc(c.note) + '</div>' : '') + '</button>';
      });
    } else {
      html += '<button class="btn-yes" onclick="answer(\'YES\', \'' + node.yes + '\')">YES</button>' +
              '<button class="btn-no" onclick="answer(\'NO\', \'' + node.no + '\')">NO</button>';
    }
  } else if (node.action) {
    html += '<h2>' + esc(node.action) + '</h2>';
    if (node.expected_output) html += '<div class="expected">Expected result: ' + esc(node.expected_output) + '</div>';
    html += cmds;
    auditLog.push('[' + node.step + '] ACTION: ' + node.action);
    if (node.commands && node.commands.length) auditLog.push('[Step 4] Commands: ' + node.commands.join(' ; '));
    if (!node.is_end) {
      html += '<button class="btn-next" onclick="goToNode(\'' + node.next + '\')">Action Completed &rarr;</button>';
    }
  }

  if (node.is_end) {
    const syncStr = JSON.stringify({ tree_id: currentTree.id, symptom: currentTree.symptom, operator: operatorName, notes: currentNotes(), audit_trail: auditLog });
    html += '<h3>Step 6: Auto-Generated Ticket Documentation</h3>' +
            '<textarea class="log" readonly>' + esc(auditLog.join('\n')) + '</textarea><br><br>' +
            '<button class="btn-next" onclick="submitTicket(' + JSON.stringify(syncStr) + ')">Save Ticket &rarr;</button>' +
            '<button class="btn-reset" onclick="showTab(\'triage\')">Discard & Start New</button>';
  } else {
    html += '<button class="btn-reset" onclick="showTab(\'triage\')">Abort</button>';
  }
  html += '</div>';
  document.getElementById('app').innerHTML = html;
}

function answer(choice, nextKey) {
  const node = currentTree.nodes[currentNodeKey];
  auditLog.push('[' + node.step + '] Q: "' + node.prompt + '" -> Operator answered: ' + choice);
  goToNode(nextKey);
}

async function submitTicket(payload) {
  let body;
  try { body = JSON.parse(payload); } catch(e) { toast('Error encoding ticket', true); return; }
  body.notes = body.notes || currentNotes();
  const res = await fetch('/api/tickets', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body)
  });
  if (!res.ok) {
    const txt = await res.text();
    toast('Failed to save ticket: ' + txt, true);
    return;
  }
  const saved = await res.json();
  toast('Ticket ' + saved.id + ' saved permanently.');
  await refreshTickets();
  showTab('history');
}

/* ---------------- TICKET HISTORY ---------------- */
async function refreshTickets() {
  const res = await fetch('/api/tickets');
  tickets = await res.json();
}

async function renderHistory(q) {
  if (!tickets.length) await refreshTickets();
  const query = (q||'').toLowerCase();
  const qp = query ? ('?q=' + encodeURIComponent(query)) : '';
  const res = await fetch('/api/tickets' + qp);
  tickets = await res.json();
  let html = '<div class="row"><div><input type="text" placeholder="Search tickets by tree id, symptom, operator, or text..." oninput="renderHistory(this.value)" value="' + esc(q) + '"></div>' +
             '<div style="flex:0 0 auto;margin-top:2px"><button class="btn-next btn-small" onclick="exportTickets()">Export Tickets (CSV)</button></div></div>';
  if (!tickets.length) html += '<div class="card muted">No saved tickets yet. Complete a diagnosis to generate one.</div>';
  tickets.forEach(t => {
    html += '<div class="card ticket" onclick="viewTicket(\'' + t.id + '\')">' +
            '<span class="badge">' + esc(t.tree_id) + '</span> <span class="badge badge-success">' + esc(t.id) + '</span>' +
            '<h3 style="margin:0.4rem 0;">' + esc(t.symptom) + '</h3>' +
            '<div class="muted">' + esc(t.timestamp) + ' · ' + esc(t.operator || 'anonymous') + '</div>' +
            '</div>';
  });
  document.getElementById('app').innerHTML = html;
}

function viewTicket(id) {
  const t = tickets.find(x => x.id === id);
  if (!t) { toast('Ticket not found', true); return; }
  const steps = (t.audit_trail && t.audit_trail.length) ? '<pre class="trail">' + esc(t.audit_trail.join('\n')) + '</pre>' : '<div class="muted">No audit trail recorded.</div>';
  document.getElementById('app').innerHTML =
    '<div class="card">' +
    '<div class="step-label">Ticket ' + esc(t.id) + '</div>' +
    '<h2>' + esc(t.symptom) + '</h2>' +
    '<p><span class="badge">' + esc(t.tree_id) + '</span> <span class="muted">' + esc(t.timestamp) + '</span></p>' +
    (t.operator ? '<p><b>Operator:</b> ' + esc(t.operator) + '</p>' : '') +
    (t.notes ? '<p><b>Notes:</b> ' + esc(t.notes) + '</p>' : '') +
    (t.resolution ? '<p><b>Resolution:</b> ' + esc(t.resolution) + '</p>' : '') +
    '<h3>Step-by-Step Audit Trail</h3>' + steps +
    '<br><div class="row"><button class="btn-next" onclick="renderHistory(\'\')">&larr; Back</button>' +
    (t.resolution ? '' : '<button class="btn-next" onclick="resolveTicket(\'' + t.id + '\')">Mark Resolved</button>') +
    '</div></div>';
}

async function resolveTicket(id) {
  const t = tickets.find(x => x.id === id);
  const resolution = prompt('Resolution / root-cause summary for ticket ' + id + ':');
  if (resolution == null) return;
  t.resolution = resolution;
  const res = await fetch('/api/tickets/' + id, { method: 'PUT', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ resolution: resolution }) });
  if (!res.ok) { toast('Failed to update ticket', true); return; }
  toast('Ticket updated.');
  await refreshTickets();
  viewTicket(id);
}

function exportTickets() {
  if (!tickets.length) { toast('No tickets to export.', true); return; }
  window.location.href = '/api/tickets/export';
}

/* ---------------- IT QUICK REFERENCE ---------------- */
const REF_PORTS = [
  ['20/21','FTP'],
  ['22','SSH (Secure Shell)'],
  ['23','Telnet (insecure)'],
  ['25','SMTP (email send)'],
  ['53','DNS'],
  ['67/68','DHCP (server/client)'],
  ['80','HTTP'],
  ['110','POP3 (email receive)'],
  ['123','NTP (time sync)'],
  ['137-139','NetBIOS'],
  ['143','IMAP (email receive)'],
  ['443','HTTPS'],
  ['445','SMB / CIFS file sharing'],
  ['3389','RDP (Remote Desktop)'],
  ['53','DNS query'],
  ['69','TFTP'],
  ['161/162','SNMP (agent/trap)'],
  ['3389','RDP'],
  ['993','IMAPS (secure)'],
  ['995','POP3S (secure)'],
  ['587','SMTP submission (TLS)'],
  ['2525','SMTP alternates']
];

const REF_HTTP = [
  ['100','Continue'],
  ['200','OK'],
  ['301','Moved Permanently'],
  ['302','Found (redirect)'],
  ['400','Bad Request'],
  ['401','Unauthorized'],
  ['403','Forbidden'],
  ['404','Not Found'],
  ['405','Method Not Allowed'],
  ['408','Request Timeout'],
  ['429','Too Many Requests'],
  ['500','Internal Server Error'],
  ['502','Bad Gateway'],
  ['503','Service Unavailable'],
  ['504','Gateway Timeout']
];

const REF_BSOD = [
  ['0x0000000A','IRQL_NOT_LESS_OR_EQUAL','Bad driver / bad RAM; update drivers, test memory'],
  ['0x0000001E','KMODE_EXCEPTION_NOT_HANDLED','Faulty driver or hardware'],
  ['0x0000003B','SYSTEM_SERVICE_EXCEPTION','Driver issue; run Windows Memory Diagnostic'],
  ['0x0000007B','INACCESSIBLE_BOOT_DEVICE','Boot device/disk failure; check SATA/BIOS'],
  ['0x0000007E','SYSTEM_THREAD_EXCEPTION_NOT_HANDLED','GPU/driver or hardware fault'],
  ['0x00000050','PAGE_FAULT_IN_NONPAGED_AREA','Faulty RAM or driver'],
  ['0x000000C2','BAD_POOL_CALLER','Driver misuse of memory pool'],
  ['0x000000C4','DRIVER_VERIFIER_DETECTED_VIOLATION','Driver exposed by Driver Verifier'],
  ['0x000000D1','DRIVER_IRQL_NOT_LESS_OR_EQUAL','Network/device driver issue'],
  ['0x000000EF','CRITICAL_PROCESS_DIED','System process crash; malware or OS corruption'],
  ['0xC000021A','STATUS_SYSTEM_PROCESS_TERMINATED','Kernel-mode corruption'],
  ['0x0000009F','DRIVER_POWER_STATE_FAILURE','Power management / sleep wake driver fault']
];

const REF_BEEP = [
  ['1 short','System booted okay / normal POST'],
  ['1 long, 2 short','Video adapter failure'],
  ['1 long, 3 short','Video memory failure'],
  ['2 short','POST failure (any)'],
  ['3 short','Base memory read/write error'],
  ['4 short','System timer failure / memory'],
  ['5 short','CPU failure'],
  ['6 short','Keyboard controller failure'],
  ['7 short','Virtual processor / CPU interrupt error'],
  ['9 short','BIOS ROM checksum failure'],
  ['10 short','CMOS shutdown register failure'],
  ['Continuous long','RAM not detected / memory failure'],
  ['Repeating short','Power supply or system board issue']
];

const REF_LED = [
  ['No power light','Dead PSU, bad outlet, or system board'],
  ['Power LED on, no display','PSU works; check video cable, monitor, reseat RAM/GPU'],
  ['Blinking amber (LCD)','OS in sleep/lid closed; wake or reseat display'],
  ['Solid amber battery','Battery critically low / charging'],
  ['Flashing battery','Battery not detected / charger not connected'],
  ['4 long blinks then long (HDD)','HDD failure'],
  ['8 short blinks (LCD)','Display connection failure'],
  ['2x blink (beep) pause repeat','RAM failure, reseat modules']
];

function quickSub(title, cols, rows, filter, book) {
  const qs = (filter||'').toLowerCase();
  const f = rows.filter(r => !qs || r.join(' ').toLowerCase().includes(qs));
  let html = '<input type="text" placeholder="Search ' + title + '..." oninput="quickFilter(\'' + book + '\', this.value)" value="' + esc(filter) + '">';
  html += '<table class="ref"><tr>' + cols.map(c => '<th>' + esc(c) + '</th>').join('') + '</tr>';
  f.forEach(r => { html += '<tr>' + r.map(c => '<td>' + esc(c) + '</td>').join('') + '</tr>'; });
  if (!f.length) html += '<tr><td colspan="' + cols.length + '">No matches.</td></tr>';
  html += '</table>';
  return html;
}
let quickFilters = { ports:'', http:'', bsod:'', beep:'', led:'' };
function quickFilter(book, v) { quickFilters[book] = v; renderQuickRef(book); }

function renderQuickRef(book) {
  document.getElementById('app').innerHTML =
    '<div class="card">' +
    '<h2>IT Quick Reference</h2>' +
    '<div class="quick-nav">' +
    '<button class="' + (book==='ports'?'active':'') + '" onclick="renderQuickRef(\'ports\')">Common Ports</button>' +
    '<button class="' + (book==='http'?'active':'') + '" onclick="renderQuickRef(\'http\')">HTTP Codes</button>' +
    '<button class="' + (book==='bsod'?'active':'') + '" onclick="renderQuickRef(\'bsod\')">BSOD Codes</button>' +
    '<button class="' + (book==='beep'?'active':'') + '" onclick="renderQuickRef(\'beep\')">BIOS Beep Codes</button>' +
    '<button class="' + (book==='led'?'active':'') + '" onclick="renderQuickRef(\'led\')">Indicator LEDs</button>' +
    '<button class="' + (book==='cidr'?'active':'') + '" onclick="renderQuickRef(\'cidr\')">IPv4 CIDR Calculator</button>' +
    '</div></div>';
  let body = '';
  if (book === 'ports') body = quickSub('Ports', ['Port','Service'], REF_PORTS, quickFilters.ports, 'ports');
  else if (book === 'http') body = quickSub('HTTP Status Codes', ['Code','Meaning'], REF_HTTP, quickFilters.http, 'http');
  else if (book === 'bsod') body = quickSub('BSOD Stop Codes', ['Code','Name','Troubleshoot'], REF_BSOD, quickFilters.bsod, 'bsod');
  else if (book === 'beep') body = quickSub('BIOS Beep Codes', ['Beep Pattern','Meaning'], REF_BEEP, quickFilters.beep, 'beep');
  else if (book === 'led') body = quickSub('Indicator LEDs', ['Pattern','Meaning'], REF_LED, quickFilters.led, 'led');
  else if (book === 'cidr') body = renderCidr();
  document.getElementById('app').insertAdjacentHTML('beforeend', '<div class="card">' + body + '</div>');
}

function renderCidr() {
  let html =
    '<h2>IPv4 Subnet / CIDR Calculator</h2>' +
    '<div class="calcio">' +
    '  <div style="flex:1"><label class="muted">IP address (e.g. 192.168.1.15)</label>' +
    '    <input type="text" id="cidr_ip" value="192.168.1.15" oninput="calcCidr()" placeholder="192.168.1.15"></div>' +
    '  <div style="flex:0 0 180px"><label class="muted">Prefix length (0-32)</label>' +
    '    <input type="number" id="cidr_pre" value="24" min="0" max="32" oninput="calcCidr()"></div>' +
    '</div>' +
    '<div id="cidr_out" class="card" style="background:#0f172a"></div>';
  setTimeout(calcCidr, 0);
  return html;
}

function calcCidr() {
  const out = document.getElementById('cidr_out');
  if (!out) return;
  const ipEl = document.getElementById('cidr_ip');
  const preEl = document.getElementById('cidr_pre');
  let ipStr = ipEl.value.trim();
  let pre = parseInt(preEl.value, 10);
  const parts = ipStr.split('.').map(x => parseInt(x, 10));
  if (parts.length !== 4 || parts.some(isNaN) || parts.some(x => x < 0 || x > 255) || isNaN(pre) || pre < 0 || pre > 32) {
    out.innerHTML = '<div class="err">Enter a valid IP and prefix length (0-32).</div>';
    return;
  }
  const ip32 = ((parts[0]<<24)|(parts[1]<<16)|(parts[2]<<8)|parts[3]) >>> 0;
  const mask = pre === 0 ? 0 : (0xFFFFFFFF << (32 - pre)) >>> 0;
  const net = (ip32 & mask) >>> 0;
  const bcast = (ip32 | (~mask >>> 0)) >>> 0;
  const toOct = v => [(v>>>24)&255, (v>>>16)&255, (v>>>8)&255, v&255].join('.');
  const hosts = pre >= 31 ? (pre === 31 ? 2 : 1) : Math.max(0, Math.pow(2, 32-pre) - 2);
  out.innerHTML =
    '<table class="ref">' +
    '<tr><td><b>IP Address</b></td><td>' + toOct(ip32) + '</td></tr>' +
    '<tr><td><b>Subnet Mask</b></td><td>/' + pre + ' = ' + toOct(mask) + '</td></tr>' +
    '<tr><td><b>Network / Subnet</b></td><td>' + toOct(net) + '/' + pre + '</td></tr>' +
    '<tr><td><b>Broadcast</b></td><td>' + toOct(bcast) + '</td></tr>' +
    '<tr><td><b>Usable Hosts</b></td><td>' + hosts + ' (' + toOct((net+1)>>>0) + ' - ' + toOct((bcast-1)>>>0) + ')</td></tr>' +
    '</table>';
}

/* ---------------- TREE EDITOR ---------------- */
function renderEditorList() {
  document.getElementById('app').innerHTML =
    '<div class="card"><button class="btn-next" onclick="newTree()">+ New Tree</button> ' +
    '<button class="btn-reset" onclick="reloadTrees()">Reload from File (discard unsaved edits)</button>' +
    '<div class="muted" style="margin-top:1rem">Select a tree to edit visually. Changes save back to databank.json via validation.</div></div>';
  databank.forEach(t => {
    document.getElementById('app').insertAdjacentHTML('beforeend',
      '<div class="card tree-item" onclick="openEditor(\'' + t.id + '\')">' +
      '<span class="badge">' + esc(t.category) + ' (' + esc(t.id) + ')</span>' +
      '<h3 style="margin:0.25rem 0 0 0;">' + esc(t.symptom) + '</h3>' +
      '<div class="muted">start: ' + esc(t.start_node) + ' · ' + Object.keys(t.nodes||{}).length + ' nodes</div>' +
      '</div>');
  });
}

async function reloadTrees() {
  const res = await fetch('/api/databank');
  databank = await res.json();
  toast('Databank reloaded from file.');
  renderEditorList();
}

function newTree() {
  const empty = {
    id: 'NEW-' + Date.now(),
    category: '',
    symptom: '',
    keywords: [],
    step1_intake: ['Ask user: What exactly is the problem and when did it start?', 'Check: Is the issue isolated to one device or system-wide?', 'Safety Check: Save work / back up data before making changes.'],
    start_node: 'N1',
    nodes: {
      'N1': { step: 'Step 2 & 3: Theory & Test (Obvious)', prompt: 'Is the most obvious cause confirmed?', instruction: 'State the first obvious check here.', yes: 'N2', no: 'F1' },
      'N2': { step: 'Step 4: Plan & Implement', action: 'Describe the fix for the confirmed cause here.', next: 'DONE' },
      'F1': { step: 'Step 4: Plan & Implement', action: 'Describe the alternate action here.', next: 'DONE' },
      'DONE': { step: 'Step 6: Document Findings', action: 'Ticket resolved. Document the outcome.', is_end: true }
    }
  };
  editorState = { isNew: true, tree: empty };
  renderTreeEditor(empty);
}

function openEditor(id) {
  const tree = databank.find(t => t.id === id);
  if (!tree) return;
  editorState = { isNew: false, tree: JSON.parse(JSON.stringify(tree)) };
  renderTreeEditor(tree);
}

function renderTreeEditor(t) {
  const nodeCount = Object.keys(t.nodes||{}).length;
  document.getElementById('app').innerHTML =
    '<div class="card">' +
    '<div class="step-label">' + (editorState.isNew ? 'New Tree' : 'Edit Tree ' + esc(t.id)) + '</div>' +
    '<div class="row">' +
    '<div><label>Tree ID</label><input type="text" id="e_id" value="' + esc(t.id) + '" oninput="editorUpdates()"></div>' +
    '<div><label>Category</label><input type="text" id="e_cat" value="' + esc(t.category) + '" oninput="editorUpdates()"></div>' +
    '</div>' +
    '<label>Symptom</label><input type="text" id="e_sym" value="' + esc(t.symptom) + '" oninput="editorUpdates()">' +
    '<label>Keywords (comma-separated)</label><input type="text" id="e_kw" value="' + esc((t.keywords||[]).join(', ')) + '" oninput="editorUpdates()">' +
    '<label>Start Node</label><input type="text" id="e_start" value="' + esc(t.start_node) + '" oninput="editorUpdates()" style="max-width:200px">' +
    '<label>Step 1 Intake (one item per line)</label>' +
    '<textarea id="e_intake" rows="5" oninput="editorUpdates()" style="height:auto">' + esc((t.step1_intake||[]).join('\n')) + '</textarea>' +
    '<div class="muted">Nodes: ' + nodeCount + '</div>' +
    '<button class="btn-next btn-small" onclick="addNodePrompt()">+ Add Question Node</button> ' +
    '<button class="btn-next btn-small" onclick="addNodeAction()">+ Add Action Node</button> ' +
    '<button class="btn-next btn-small" onclick="addNodeEnd()">+ Add End Node</button>' +
    '</div>' +
    '<div id="nodesArea"></div>' +
    '<div id="editorActions" class="card">' +
    '<button class="btn-next" onclick="saveTree()">Validate & Save to databank.json</button> ' +
    '<button class="btn-reset" onclick="renderEditorList()">Cancel</button>' +
    '</div>';
  renderNodesArea(t);
}

function editorUpdates() {
  const t = editorState.tree;
  const idVal = document.getElementById('e_id');
  const catVal = document.getElementById('e_cat');
  const symVal = document.getElementById('e_sym');
  const kwVal = document.getElementById('e_kw');
  const startVal = document.getElementById('e_start');
  const intakeVal = document.getElementById('e_intake');
  if (t && catVal) t.category = catVal.value;
  if (t && symVal) t.symptom = symVal.value;
  if (t && kwVal) t.keywords = kwVal.value.split(',').map(x => x.trim()).filter(Boolean);
  if (t && startVal) t.start_node = startVal.value;
  if (t && intakeVal) t.step1_intake = intakeVal.value.split('\n').map(x => x.trim()).filter(Boolean);
  if (t && idVal) t.id = idVal.value.trim() || t.id;
}

function ensureNodes() {
  if (!editorState.tree.nodes) editorState.tree.nodes = {};
  return editorState.tree.nodes;
}

function addNodePrompt() {
  const nodes = ensureNodes();
  const key = 'Q' + (Object.keys(nodes).length + 1);
  nodes[key] = { step: 'Step 2 & 3: Theory & Test', prompt: 'New question?', instruction: 'Instructions for the check.', yes: 'DONE', no: 'DONE' };
  toast('Question node ' + key + ' added.');
  renderTreeEditor(editorState.tree);
}

function addNodeAction() {
  const nodes = ensureNodes();
  const key = 'A' + (Object.keys(nodes).length + 1);
  nodes[key] = { step: 'Step 4: Plan & Implement', action: 'Describe the action here.', next: 'DONE' };
  toast('Action node ' + key + ' added.');
  renderTreeEditor(editorState.tree);
}

function addNodeEnd() {
  const nodes = ensureNodes();
  let key = 'DONE' + Object.keys(nodes).length;
  nodes[key] = { step: 'Step 6: Document Findings', action: 'Ticket resolved. Document the outcome.', is_end: true };
  toast('End node ' + key + ' added.');
  renderTreeEditor(editorState.tree);
}

function nodeKeyOptions(nodes, selected) {
  return Object.keys(nodes).map(k => '<option value="' + esc(k) + '" ' + (k === selected ? 'selected' : '') + '>' + esc(k) + '</option>').join('');
}

function renderNodesArea(t) {
  const nodes = t.nodes || {};
  const keys = Object.keys(nodes);
  let html = '';
  keys.forEach(k => {
    const n = nodes[k];
    const isQ = !!n.prompt;
    const typeLabel = n.is_end ? 'END' : (isQ ? 'QUESTION' : 'ACTION');
    const typeCls = n.is_end ? 't-end' : (isQ ? 't-question' : 't-action');
    html += '<div class="node-box" id="node_' + esc(k) + '">' +
      '<span class="node-type ' + typeCls + '">' + typeLabel + '</span> <b>' + esc(k) + '</b> ' +
      '<button class="btn-danger btn-small" onclick="deleteNode(\'' + esc(k) + '\')">Delete</button>' +
      '<br><label>Key</label><input type="text" value="' + esc(k) + '" onchange="renameNode(\'' + esc(k) + '\', this.value)" style="max-width:200px">' +
      '<label>Step</label><select id="nfstep_' + esc(k) + '" onchange="setNodeField(\'' + esc(k) + '\', \'step\', this.value)">' +
        STEP_OPTIONS.map(s => '<option value="' + esc(s) + '" ' + (n.step === s ? 'selected' : '') + '>' + esc(s) + '</option>').join('') +
      '</select>' +
      (n.is_end ? '' :
        (isQ ?
          '<div class="row"><div><label>Prompt</label><textarea rows="2" oninput="setNodeField(\'' + esc(k) + '\', \'prompt\', this.value)">' + esc(n.prompt) + '</textarea></div></div>' +
          '<label>Instruction</label><textarea rows="2" oninput="setNodeField(\'' + esc(k) + '\', \'instruction\', this.value)">' + esc(n.instruction || '') + '</textarea>' +
          '<div class="row"><div><label>YES &rarr; target</label><select id="nfyes_' + esc(k) + '" onchange="setNodeField(\'' + esc(k) + '\', \'yes\', this.value)">' + nodeKeyOptions(nodes, n.yes) + '</select></div>' +
          '<div><label>NO &rarr; target</label><select id="nfno_' + esc(k) + '" onchange="setNodeField(\'' + esc(k) + '\', \'no\', this.value)">' + nodeKeyOptions(nodes, n.no) + '</select></div></div>'
        :
          '<label>Action</label><textarea rows="2" oninput="setNodeField(\'' + esc(k) + '\', \'action\', this.value)">' + esc(n.action || '') + '</textarea>' +
          '<div class="row"><div><label>Next &rarr; target</label><select id="nfnext_' + esc(k) + '" onchange="setNodeField(\'' + esc(k) + '\', \'next\', this.value)">' + nodeKeyOptions(nodes, n.next) + '</select></div></div>'
        ));
    html += '</div>';
  });
  document.getElementById('nodesArea').innerHTML = html;
}

function setNodeField(key, field, val) {
  const t = editorState.tree;
  if (!t.nodes[key]) t.nodes[key] = {};
  t.nodes[key][field] = val;
}

function renameNode(oldKey, newKey) {
  const t = editorState.tree;
  const nodes = t.nodes;
  newKey = newKey.trim();
  if (!newKey || newKey === oldKey) { renderTreeEditor(t); return; }
  if (nodes[newKey]) { toast('Node key ' + newKey + ' already exists.', true); renderTreeEditor(t); return; }
  // rewire references
  nodes[newKey] = nodes[oldKey];
  delete nodes[oldKey];
  if (t.start_node === oldKey) t.start_node = newKey;
  Object.keys(nodes).forEach(k => {
    const n = nodes[k];
    if (n.yes === oldKey) n.yes = newKey;
    if (n.no === oldKey) n.no = newKey;
    if (n.next === oldKey) n.next = newKey;
  });
  toast('Renamed ' + oldKey + ' to ' + newKey);
  renderTreeEditor(t);
}

function deleteNode(key) {
  const t = editorState.tree;
  const nodes = t.nodes;
  if (!nodes[key]) return;
  delete nodes[key];
  // clean dangling references
  Object.keys(nodes).forEach(k => {
    const n = nodes[k];
    if (n.yes === key) n.yes = 'DONE';
    if (n.no === key) n.no = 'DONE';
    if (n.next === key) n.next = 'DONE';
  });
  if (t.start_node === key) {
    t.start_node = Object.keys(nodes)[0] || '';
  }
  toast('Node ' + key + ' deleted.');
  renderTreeEditor(t);
}

async function saveTree() {
  editorUpdates();
  const t = editorState.tree;
  if (!t.id || !t.symptom) { toast('Tree needs an ID and symptom.', true); return; }
  // locate index in databank by matching original index
  let target = databank;
  if (!editorState.isNew) {
    const idx = databank.findIndex(x => x.id === t.id || JSON.stringify(x) === JSON.stringify(editorState.tree));
    if (idx >= 0) target = databank.map((x, i) => i === idx ? t : x);
    else { toast('Original tree not found; will add as new.', true); target = databank.concat([t]); }
  } else {
    // avoid clobbering an existing id
    const dup = databank.find(x => x.id === t.id);
    if (dup) target = databank.map(x => x.id === t.id ? t : x);
    else target = databank.concat([t]);
  }
  const res = await fetch('/api/databank', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(target)
  });
  const resp = await res.json();
  if (!res.ok) {
    const errs = (resp.errors && resp.errors.length) ? resp.errors.join('; ') : (resp.error || JSON.stringify(resp));
    toast('Save rejected: ' + errs, true);
    return;
  }
  databank = resp.trees || target;
  toast('Saved ' + t.id + ' (' + resp.count + ' trees). Validation passed.');
  editorState = null;
  renderEditorList();
}

showTab('triage');
</script>
</body>
</html>`

func openBrowser(url string) {
	switch runtime.GOOS {
	case "linux":
		_ = exec.Command("xdg-open", url).Start()
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		_ = exec.Command("open", url).Start()
	}
}

func main() {
	store := newTicketStore(ticketsFile)

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(htmlUI))
	})

	http.HandleFunc("/api/databank", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			handleGetDatabank(w, r)
		case http.MethodPost:
			handlePostDatabank(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	http.HandleFunc("/api/tickets", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			handleGetTickets(store)(w, r)
		case http.MethodPost:
			handlePostTicket(store)(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	http.HandleFunc("/api/tickets/export", handleExportTickets(store))

	http.HandleFunc("/api/tickets/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/tickets/")
		if id == "" || r.Method != http.MethodPut {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body struct {
			Resolution string `json:"resolution"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		store.mu.Lock()
		found := false
		for i := range store.tickets {
			if store.tickets[i].ID == id {
				store.tickets[i].Resolution = body.Resolution
				found = true
				if err := store.flushLocked(); err != nil {
					store.mu.Unlock()
					http.Error(w, "failed to persist: "+err.Error(), http.StatusInternalServerError)
					return
				}
				break
			}
		}
		store.mu.Unlock()
		if !found {
			http.Error(w, "ticket not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	url := "http://localhost:" + port
	fmt.Println("Offline IT Troubleshooter running at", url)
	go openBrowser(url)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}
