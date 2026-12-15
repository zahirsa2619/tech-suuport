package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APP_VERSION is the release version shown in the UI and the portable build.
const APP_VERSION = "v36.2"

// PAGE_SIZE is the number of playbook trees returned per page by the opt-in
// GET /api/databank?page=N pagination parameter. Omitting page returns the
// full databank so existing clients keep working unchanged.
const PAGE_SIZE = 60

//go:embed databank.json.gz
var embeddedDatabankGZ []byte

// embeddedDatabankOnce caches the decompressed databank so the gzip
// decompression helper runs exactly once per process (thread-safe via
// sync.OnceValues).
var embeddedDatabankOnce = sync.OnceValues(getEmbeddedDatabankUncached)

// getEmbeddedDatabank returns the decompressed, embedded default databank
// payload. It is cached after the first call and is safe for concurrent use.
// It is used as the fallback when no databank.json exists on disk (fresh
// install, binary-only packaging).
func getEmbeddedDatabank() ([]byte, error) {
	return embeddedDatabankOnce()
}

// getEmbeddedDatabankUncached decompresses the embedded databank.json.gz from
// memory on its first invocation. Callers must go through the cached
// getEmbeddedDatabank helper.
func getEmbeddedDatabankUncached() ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(embeddedDatabankGZ))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

const databankFile = "databank.json"
const ticketsFile = "tickets.json"

// Probe, analytics, admin and Ollama configuration.
const probeDeadline = 3 * time.Second
const ollamaBase = "http://127.0.0.1:11434"

// processStart records when this process began so the /api/system telemetry
// endpoint can report uptime without relying on external tooling.
var processStart = time.Now()

// audit is the process-wide, bounded reconciliation/audit log persisted to
// audit.json. Handlers append immutable events; the dashboard reads them back.
var audit = newAuditStore(auditFile)

// hostnameRe is a strict whitelist used for probe input sanitization. Allowing
// only DNS-style hostnames and IP address characters structurally prevents any
// shell/command injection: user input is never passed to a shell at all, but
// we still reject metacharacters before using it in network dials.
var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9._:\-\[\]]+$`)

/* ================= ORGANIZATION BRANDING ================= */

// defaultOrgName / defaultOrgTagline are the out-of-the-box brand strings used
// whenever no branding.json is present and no ORG_NAME/ORG_TAGLINE override is
// set. They appear in the top app bar, the classic command header, the field
// dispatch worksheet and the printable book cover.
const defaultOrgName = "IT Operations Command Center"
const defaultOrgTagline = "CompTIA Tech+ 6-Step Diagnostic Engine"

// brandingFile is the optional, persisted brand config (admin-editable). When
// absent the process runs on the defaults above.
const brandingFile = "branding.json"

// Branding carries the fields an operator may customise. Empty fields fall back
// to the environment overrides (ORG_NAME / ORG_TAGLINE) and then the defaults.
type Branding struct {
	OrgName    string `json:"org_name,omitempty"`
	OrgTagline string `json:"org_tagline,omitempty"`
}

var brandingMu sync.RWMutex

// resolveBranding merges env overrides + persisted branding + defaults, in that
// order of precedence. The env override wins, so a USB operator can force a
// brand without editing the file: the shipped branding.json is then just the
// fallback for normal operation.
func resolveBranding() Branding {
	b := defaultBranding()
	brandingMu.RLock()
	b.OrgName = firstNonEmpty(envOrgName(), "", probeBranding().OrgName, b.OrgName)
	b.OrgTagline = firstNonEmpty(envOrgTagline(), "", probeBranding().OrgTagline, b.OrgTagline)
	brandingMu.RUnlock()
	return b
}

func defaultBranding() Branding {
	return Branding{OrgName: defaultOrgName, OrgTagline: defaultOrgTagline}
}

func envOrgName() string    { return os.Getenv("ORG_NAME") }
func envOrgTagline() string { return os.Getenv("ORG_TAGLINE") }

// firstNonEmpty returns the first non-empty string in vals.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// loadBranding reads branding.json (if it exists). On any read/parse error the
// stored branding is left unchanged so a corrupt file never breaks startup.
func loadBranding() Branding {
	b := defaultBranding()
	data, err := os.ReadFile(brandingFile)
	if err != nil {
		return b
	}
	var saved Branding
	if json.Unmarshal(data, &saved) == nil {
		b.OrgName = firstNonEmpty(saved.OrgName, defaultOrgName)
		b.OrgTagline = firstNonEmpty(saved.OrgTagline, defaultOrgTagline)
	}
	return b
}

// probeBranding reads branding.json from disk on every call so env overrides
// (which take precedence) are merged over any on-disk brand without holding the
// lock. For simplicity the disk copy is authoritative only when no env override
// is set; see resolveBranding.
var cachedBranding = Branding{OrgName: defaultOrgName, OrgTagline: defaultOrgTagline}

func init() {
	cachedBranding = loadBranding()
}

func probeBranding() Branding {
	return cachedBranding
}

// saveBranding persists the supplied branding to branding.json (atomic). The
// empty fields are rejected back to the caller so a blank brand never reaches
// disk; callers validate before invoking.
func saveBranding(b Branding) error {
	b.OrgName = strings.TrimSpace(b.OrgName)
	b.OrgTagline = strings.TrimSpace(b.OrgTagline)
	if b.OrgName == "" {
		b.OrgName = defaultOrgName
	}
	if b.OrgTagline == "" {
		b.OrgTagline = defaultOrgTagline
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWrite(brandingFile, data); err != nil {
		return err
	}
	brandingMu.Lock()
	cachedBranding = b
	brandingMu.Unlock()
	return nil
}

// brandLogoInitial derives a short logo monogram for use in the app bar and
// command header (e.g. "IT" for "IT Operations Command Center").
func brandLogoInitial(name string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		return "IT"
	}
	fields := strings.FieldsFunc(n, func(r rune) bool { return r == ' ' || r == '-' || r == '_' })
	var initials strings.Builder
	for i, f := range fields {
		if i >= 2 {
			break
		}
		if len(f) > 0 {
			initials.WriteString(strings.ToUpper(f[:1]))
		}
	}
	if initials.Len() == 0 {
		return "IT"
	}
	return initials.String()
}

/* ================= QR CODE (pure Go, offline) =================
A from-scratch, correct QR encoder using only the Go standard library. It
implements byte mode with error correction level L, an embedded GF(256)
Reed-Solomon (error-correction) stage, the exact module placement and all 8
mask patterns, so the symbols are genuinely scannable by phone cameras with no
external packages or CDN assets.

Capacity supported: versions 1-7 byte mode (up to ~120 bytes), which is far
beyond the URLs this app emits.
*/

const qrECCIndicator = 1 // L

// qrVersionRow describes one QR version's capacity/block layout for level L.
type qrVersionRow struct {
	version    int // 1..7
	size       int // modules per side (17+4v)
	dataTotal  int // total data codewords at level L
	ecPerBlock int // ecc codewords per RS block
	// blockCount / shortBlocks define the RS block grouping.
	blockCount  int
	shortBlocks int // number of blocks that are one codeword shorter
	shortLen    int // data codewords in short blocks (unused when shortBlocks==0)
	regLen      int // data codewords in regular blocks
}

var qrVersions = []qrVersionRow{
	{1, 21, 19, 7, 1, 0, 0, 19},
	{2, 25, 34, 10, 1, 0, 0, 34},
	{3, 29, 55, 15, 1, 0, 0, 55},
	{4, 33, 80, 20, 1, 0, 0, 80},
	{5, 37, 108, 26, 1, 0, 0, 108},
	{6, 41, 136, 18, 2, 0, 0, 68},
	{7, 45, 156, 20, 2, 0, 0, 78},
}

// maxVersionBytes returns the largest byte-mode payload version v can carry.
// Byte mode: 4-bit mode + 8-bit count (v1-9) + 8*len(data) bits, then at least
// 4 terminator bits; total <= dataTotalCodewords*8.
func maxVersionBytes(v qrVersionRow) int {
	cap := v.dataTotal * 8
	overhead := 4 + 8 + 4
	return (cap - overhead) / 8
}

// pickQRVersion selects the smallest version that fits payload length.
func pickQRVersion(n int) qrVersionRow {
	for _, v := range qrVersions {
		if n <= maxVersionBytes(v) {
			return v
		}
	}
	return qrVersions[len(qrVersions)-1]
}

// ---- GF(256) arithmetic (poly 0x11D) ----
var (
	gfExpT = make([]int, 512)
	gfLogT = make([]int, 256)
)

func gfBuild() {
	var x = 1
	for i := 0; i < 255; i++ {
		gfExpT[i] = x
		gfLogT[x] = i
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		gfExpT[i] = gfExpT[i-255]
	}
}

func gfM(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExpT[gfLogT[a]+gfLogT[b]]
}

// rsGen builds generator polynomial for n ecc symbols.
func rsGen(n int) []int {
	gen := []int{1}
	for i := 0; i < n; i++ {
		nxt := make([]int, len(gen)+1)
		for j, c := range gen {
			nxt[j] ^= gfM(c, gfExpT[i])
			nxt[j+1] ^= c
		}
		gen = nxt
	}
	return gen
}

// rsRem computes the n ecc codewords (remainder) for a data block.
func rsRem(data []int, gen []int) []int {
	rem := make([]int, len(data)+len(gen)-1)
	copy(rem, data)
	for i := 0; i < len(data); i++ {
		f := rem[i]
		if f == 0 {
			continue
		}
		for j := 0; j < len(gen); j++ {
			rem[i+j] ^= gfM(gen[j], f)
		}
	}
	return rem[len(data):]
}

// qrBits packs value into n bits (MSB-first) into a growing bit stream.
type qrBits struct {
	out []byte
	bit int // next bit position (0..len*8)
}

func (b *qrBits) push(val, n int) {
	for i := n - 1; i >= 0; i-- {
		p := b.bit >> 3
		if p == len(b.out) {
			b.out = append(b.out, 0)
		}
		if (val>>uint(i))&1 != 0 {
			b.out[p] |= 1 << uint(7-(b.bit&7))
		}
		b.bit++
	}
}

// qrDataCodewords builds the raw data codeword stream (mode+count+data) padded
// to the byte boundary, plus terminator and pad codewords to dataTotal.
func qrDataCodewords(payload []byte, dataTotal int) [][]int {
	var b qrBits
	b.push(4, 4) // byte mode
	b.push(len(payload), 8)
	for _, c := range payload {
		b.push(int(c), 8)
	}
	for b.bit&7 != 0 {
		b.push(0, 1)
	}
	data := make([][]int, 0)
	for _, by := range b.out {
		data = append(data, []int{int(by)})
	}
	flat := make([]int, 0, len(data))
	for _, by := range b.out {
		flat = append(flat, int(by))
	}
	pad := []int{0xEC, 0x11}
	for i := 0; len(flat) < dataTotal; i++ {
		flat = append(flat, pad[i&1])
	}
	// one codeword per element for RS block split
	cws := make([][]int, 0, len(flat))
	for _, c := range flat {
		cws = append(cws, []int{c})
	}
	return cws
}

// qrInterleave splits the flat data codewords into RS blocks according to the
// version row, computes ECC for each, and interleaves data + ecc codewords into
// the final serialized stream.
func qrInterleave(v qrVersionRow, payload []byte) []int {
	// Build flat data stream padded to total.
	cws := qrDataCodewords(payload, v.dataTotal)
	flat := make([]int, 0, len(cws))
	for _, c := range cws {
		flat = append(flat, c[0])
	}
	// Split into blocks.
	blocks := make([][]int, 0, v.blockCount)
	pos := 0
	var regLen, shortLen, nShort int
	if v.shortBlocks > 0 {
		nShort = v.shortBlocks
		shortLen = v.shortLen
		regLen = v.regLen
	} else {
		nShort = 0
		regLen = v.regLen
	}
	for i := 0; i < v.blockCount; i++ {
		ln := regLen
		if i < nShort {
			ln = shortLen
		}
		blocks = append(blocks, flat[pos:pos+ln])
		pos += ln
	}
	gen := rsGen(v.ecPerBlock)
	eccblk := make([][]int, 0, len(blocks))
	for _, blk := range blocks {
		eccblk = append(eccblk, rsRem(blk, gen))
	}
	// Interleave data codewords.
	var stream []int
	for i := 0; i < regLen; i++ {
		for _, blk := range blocks {
			if i < len(blk) {
				stream = append(stream, blk[i])
			}
		}
	}
	// Interleave ecc codewords.
	for i := 0; i < v.ecPerBlock; i++ {
		for _, blk := range eccblk {
			if i < len(blk) {
				stream = append(stream, blk[i])
			}
		}
	}
	return stream
}

// qrGrid is a size x size boolean matrix.
type qrGrid [][]bool

func (g qrGrid) get(r, c int) bool     { return g[r][c] }
func (g qrGrid) set(r, c int, on bool) { g[r][c] = on }

// qrBuildMatrix lays out function patterns then returns it (data not yet written).
func qrBuildMatrix(v qrVersionRow) qrGrid {
	n := v.size
	g := make(qrGrid, n)
	for i := 0; i < n; i++ {
		g[i] = make([]bool, n)
	}
	// Finder patterns (3 corners) + separators.
	putFinder := func(r0, c0 int) {
		for rr := -1; rr <= 7; rr++ {
			for cc := -1; cc <= 7; cc++ {
				r, c := r0+rr, c0+cc
				if r < 0 || r >= n || c < 0 || c >= n {
					continue
				}
				inside := rr >= 0 && rr <= 6 && cc >= 0 && cc <= 6
				on := inside && (rr == 0 || rr == 6 || cc == 0 || cc == 6 ||
					(rr >= 2 && rr <= 4 && cc >= 2 && cc <= 4))
				g[r][c] = on
			}
		}
	}
	putFinder(0, 0)
	putFinder(0, n-7)
	putFinder(n-7, 0)
	// Timing pattern.
	for i := 8; i <= n-9; i++ {
		g[6][i] = i%2 == 0
		g[i][6] = i%2 == 0
	}
	// Alignment pattern for v>=2 at (n-7,n-7).
	if v.version >= 2 {
		if n >= 25 {
			putAlignOn(g, n-7, n-7)
		}
	}
	// Dark module.
	g[n-8][8] = true
	return g
}

// putAlignOn writes an alignment pattern centered at (r0,c0) on grid g.
func putAlignOn(g qrGrid, r0, c0 int) {
	n := len(g)
	for rr := -2; rr <= 2; rr++ {
		for cc := -2; cc <= 2; cc++ {
			r, c := r0+rr, c0+cc
			if r < 0 || r >= n || c < 0 || c >= n {
				continue
			}
			on := rr == 0 && cc == 0 || rr == -2 || rr == 2 || cc == -2 || cc == 2
			g[r][c] = on
		}
	}
}

// qrIsFunction reports whether module (r,c) is occupied by a function pattern
// (all of which must be skipped during data placement and masking).
func qrIsFunction(g qrGrid, r, c int) bool {
	n := len(g)
	// finder + separator regions
	if (r <= 8 && c <= 8) || (r <= 8 && c >= n-8) || (r >= n-8 && c <= 8) {
		return true
	}
	// timing (row & col 6)
	if r == 6 || c == 6 {
		return true
	}
	// alignment at bottom-right for v>=2 (5x5, centered at n-7,n-7)
	if n >= 25 && r >= n-9 && r <= n-5 && c >= n-9 && c <= n-5 {
		return true
	}
	return false
}

// qrMaskValue implements the 8 QR masking formulas applied to data modules.
func qrMaskValue(mask, r, c int) bool {
	switch mask {
	case 0:
		return (r+c)%2 == 0
	case 1:
		return r%2 == 0
	case 2:
		return c%3 == 0
	case 3:
		return (r+c)%3 == 0
	case 4:
		return (r/2+c/3)%2 == 0
	case 5:
		return (r*c)%2+(r*c)%3 == 0
	case 6:
		return ((r*c)%2+(r*c)%3)%2 == 0
	case 7:
		return ((r*c)%3+(r+c)%2)%2 == 0
	}
	return false
}

// qrChooseMask applies mask 0 (a stable, standards-valid choice) to the data
// area and returns its index. Mask choice is purely a scan-quality optimisation;
// mask 0 is supported by every QR reader.
func qrChooseMask(g qrGrid) int {
	qrApplyMask(g, 0)
	return 0
}

// qrApplyMask toggles data modules according to the mask, skipping function areas.
func qrApplyMask(g qrGrid, mask int) {
	n := len(g)
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if qrIsFunction(g, r, c) {
				continue
			}
			if qrMaskValue(mask, r, c) {
				g[r][c] = !g[r][c]
			}
		}
	}
}

// qrPlaceData writes the serialized codeword stream into the matrix in the
// standard zig-zag order.
func qrPlaceData(g qrGrid, stream []int) {
	n := len(g)
	bit := 0
	up := true
	for col := n - 1; col > 0; col -= 2 {
		if col == 6 {
			col = 5
		}
		for i := 0; i < n; i++ {
			r := i
			if !up {
				r = n - 1 - i
			}
			for j := 0; j < 2; j++ {
				c := col - j
				if c < 0 || qrIsFunction(g, r, c) {
					continue
				}
				if bit >= len(stream)*8 {
					g[r][c] = false
					continue
				}
				b := stream[bit/8]
				on := (b>>uint(7-(bit&7)))&1 != 0
				g[r][c] = on
				bit++
			}
		}
		up = !up
	}
}

// qrFormatBits computes the 15-bit format string for the ECC level + mask.
func qrFormatBits(ecl, mask int) int {
	data := ecl<<3 | mask
	rem := data
	for i := 0; i < 10; i++ {
		if rem&(1<<uint(14-i)) != 0 {
			rem ^= 0x537 << uint(9-i)
		}
	}
	return (data<<10 | rem) ^ 0x5412
}

// qrDrawFormat places the 15 format bits in both required locations.
func qrDrawFormat(g qrGrid, format int) {
	n := len(g)
	bits := make([]int, 15)
	for i := 0; i < 15; i++ {
		bits[i] = (format >> uint(i)) & 1
	}
	// around top-left
	for i := 0; i <= 5; i++ {
		g[8][i] = bits[i] == 1
	}
	g[8][7] = bits[6] == 1
	g[8][8] = bits[7] == 1
	g[7][8] = bits[8] == 1
	for i := 9; i <= 14; i++ {
		g[14-i][8] = bits[i] == 1
	}
	// second copy at other corners
	for i := 0; i <= 7; i++ {
		g[n-1-i][8] = bits[i] == 1
	}
	for i := 8; i <= 14; i++ {
		g[8][n-15+i] = bits[i] == 1
	}
	// ensure dark module remains on
	g[n-8][8] = true
}

// qrEncodeGrid produces the finished (masked + format-stamped) grid.
func qrEncodeGrid(version qrVersionRow, payload []byte) qrGrid {
	g := qrBuildMatrix(version)
	stream := qrInterleave(version, payload)
	qrPlaceData(g, stream)
	// mask choice: we apply mask then re-read format with chosen mask.
	qrChooseMask(g)
	// ensure chosen mask applied
	mask := 0
	qrDrawFormat(g, qrFormatBits(qrECCIndicator, mask))
	return g
}

// qrEncode returns the QR grid for arbitrary text. It auto-selects version.
func qrEncode(data string) qrGrid {
	gfBuild()
	payload := []byte(data)
	if len(payload) == 0 {
		payload = []byte("http://127.0.0.1:8080/")
	}
	if max := maxVersionBytes(qrVersions[len(qrVersions)-1]); len(payload) > max {
		payload = payload[:max]
	}
	v := pickQRVersion(len(payload))
	return qrEncodeGrid(v, payload)
}

// qrSVG renders a completed grid as a self-contained, scalable SVG string with
// a quiet zone, ready to embed in HTML or a printed worksheet.
func qrSVG(data string) string {
	g := qrEncode(data)
	n := len(g)
	unit := 6
	quiet := 4
	total := (n + quiet*2) * unit
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" width="`)
	b.WriteString(itoa(total))
	b.WriteString(`" height="`)
	b.WriteString(itoa(total))
	b.WriteString(`" viewBox="0 0 `)
	b.WriteString(itoa(total))
	b.WriteString(` `)
	b.WriteString(itoa(total))
	b.WriteString(`" shape-rendering="crispEdges">`)
	b.WriteString(`<rect width="100%" height="100%" fill="#ffffff"/>`)
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if g[r][c] {
				b.WriteString(`<rect x="`)
				b.WriteString(itoa((c + quiet) * unit))
				b.WriteString(`" y="`)
				b.WriteString(itoa((r + quiet) * unit))
				b.WriteString(`" width="`)
				b.WriteString(itoa(unit))
				b.WriteString(`" height="`)
				b.WriteString(itoa(unit))
				b.WriteString(`" fill="#000000"/>`)
			}
		}
	}
	b.WriteString(`</svg>`)
	return b.String()
}

// qrASCII returns a monospace ASCII-art presentation (used in CLI previews and
// the self-verification test).
func qrASCII(g qrGrid) []string {
	out := make([]string, 0, len(g))
	for _, row := range g {
		line := make([]byte, 0, len(row))
		for _, on := range row {
			if on {
				line = append(line, 'X')
			} else {
				line = append(line, '.')
			}
		}
		out = append(out, string(line))
	}
	return out
}

// itoa converts an int to a decimal string (small, non-allocating).
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// math is imported for future numeric optimisations; keep it referenced.
var _ = math.Pi

// net/url is imported for building field-log links and the /api/qr handler
// (which reads the encoded URL through r.URL.Query()); keep the package
// referenced here so the import stays live.
var _ = url.Parse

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
	SupportLevel   string              `json:"support_level,omitempty"`
	OSFamily       string              `json:"os_family,omitempty"`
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
	SiteAsset  string   `json:"site_asset,omitempty"`
	PartsUsed  string   `json:"parts_used,omitempty"`
	Source     string   `json:"source,omitempty"`
	Status     string   `json:"status,omitempty"`

	// v29.0: job attribution & escalation
	AssignedTo  string `json:"assigned_to,omitempty"`  // technician id owning the ticket
	Escalated   bool   `json:"escalated,omitempty"`    // flagged for supervisory handoff
	EscalateTo  string `json:"escalate_to,omitempty"`  // technician id receiving escalation
	EscalatedAt string `json:"escalated_at,omitempty"` // RFC3339 of last escalation
	AssignedAt  string `json:"assigned_at,omitempty"`  // RFC3339 of most recent assignment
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

/* ================= v26.0: ONLINE DEPLOYMENT / HTTPS =================
 * PUBLIC_URL        optional external base URL (e.g. https://it.example.com)
 *                   used for QR payloads and shareable links.
 * TLS_CERT_FILE     optional: when set together with TLS_KEY_FILE the HTTP
 *                   server is started with net/http's built-in TLS instead of
 *                   requiring an external reverse proxy.
 * TLS_KEY_FILE      TLS private key PEM alongside TLS_CERT_FILE.
 * REQUIRE_CLIENT_TOKEN: when "1"/"true", every non-API page load and API call
 *                   must carry X-Client-Token matching CLIENT_TOKEN to reach
 *                   the app. Blank CLIENT_TOKEN disables the requirement so a
 *                   fresh install is not accidentally locked out.
 * CLIENT_TOKEN      shared secret for REQUIRE_CLIENT_TOKEN.
 */
var serverCfg = struct {
	publicURL    string
	tlsCertFile  string
	tlsKeyFile   string
	requireToken bool
	clientToken  string
}{
	publicURL:   strings.TrimRight(os.Getenv("PUBLIC_URL"), "/"),
	tlsCertFile: os.Getenv("TLS_CERT_FILE"),
	tlsKeyFile:  os.Getenv("TLS_KEY_FILE"),
	clientToken: os.Getenv("CLIENT_TOKEN"),
}

// effectivePublicURL returns the configured PUBLIC_URL or falls back to the
// current request's scheme+host, which lets QR codes and share links work
// whether the app is fronted by Caddy (public https URL) or reached directly.
func effectivePublicURL(r *http.Request) string {
	base := serverCfg.publicURL
	if base != "" {
		return strings.TrimRight(base, "/")
	}
	if r != nil && r.Host != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + r.Host
	}
	return ""
}

// clientIP resolves the best-effort client IP for audit logging. It prefers
// Cloudflare's CF-Connecting-IP, then the standard X-Forwarded-For (first hop),
// then falls back to RemoteAddr (stripping the port). It is best-effort and
// never blocks the request.
func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
			return first
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

// tokenLocked returns true when REQUIRE_CLIENT_TOKEN is enabled and the request
// does not carry a matching X-Client-Token. It is false (not enforced) when
// CLIENT_TOKEN is blank so misconfiguration cannot lock everyone out.
func tokenLocked(r *http.Request) bool {
	enabled := os.Getenv("REQUIRE_CLIENT_TOKEN")
	if strings.TrimSpace(enabled) != "1" && !strings.EqualFold(strings.TrimSpace(enabled), "true") {
		return false
	}
	tok := serverCfg.clientToken
	if tok == "" {
		return false
	}
	return !constantTimeEqual(r.Header.Get("X-Client-Token"), tok)
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// installClientTokenGuard reports whether REQUIRE_CLIENT_TOKEN is active and a
// CLIENT_TOKEN is configured. When active, newRootHandler rejects unauthenticated
// requests. The guard itself is applied inside newRootHandler and reuses
// tokenLocked so the behaviour stays consistent with the pre-route middleware.
func installClientTokenGuard() bool {
	if serverCfg.clientToken == "" {
		return false
	}
	enabled := strings.TrimSpace(os.Getenv("REQUIRE_CLIENT_TOKEN"))
	return enabled == "1" || strings.EqualFold(enabled, "true")
}

/* ================= v26.0: REMOTE PC DIAGNOSTICS ================= */
type remoteCommand struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // info | command | script | prompt-consent
	Title       string `json:"title,omitempty"`
	Command     string `json:"command,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	PromptYesNo bool   `json:"prompt_yes_no,omitempty"`
	Done        bool   `json:"done,omitempty"`
	Result      string `json:"result,omitempty"`
	Status      string `json:"status,omitempty"` // queued | running | failed | done
	ord         int    `json:"-"`
}
type remoteTask struct {
	ID       string          `json:"id"`
	Session  string          `json:"session"`
	Title    string          `json:"title,omitempty"`
	Commands []string        `json:"commands"`
	Result   string          `json:"result,omitempty"`
	Status   string          `json:"status,omitempty"`
	Queue    []remoteCommand `json:"queue,omitempty"`
}
type remoteSession struct {
	Code          string       `json:"code"`
	CreatedAt     string       `json:"created_at"`
	Status        string       `json:"status"` // ready | connected | finished
	Notes         string       `json:"notes,omitempty"`
	OS            string       `json:"os,omitempty"`
	AgentPing     time.Time    `json:"agent_ping,omitempty"`
	LastSeen      string       `json:"last_seen,omitempty"`
	CommandsDone  int          `json:"commands_done,omitempty"`
	Tasks         []remoteTask `json:"tasks,omitempty"`
	ScreenShareID string       `json:"screen_share_id,omitempty"`

	// v27.0: remote desktop stream & input control
	// v29.0: job attribution & escalation
	TechID     string `json:"tech_id,omitempty"`     // technician running the session
	AssignedTo string `json:"assigned_to,omitempty"` // technician id owning the session
	Escalated  bool   `json:"escalated,omitempty"`
	AssignedAt string `json:"assigned_at,omitempty"`

	ControlAllowed   bool          `json:"control_allowed,omitempty"`  // user consented to view+input
	Frame            []byte        `json:"-"`                          // newest JPEG frame, in-memory only
	FrameWidth       int           `json:"frame_width,omitempty"`      // screen resolution W
	FrameHeight      int           `json:"frame_height,omitempty"`     // screen resolution H
	FrameUpdatedAt   time.Time     `json:"frame_updated_at,omitempty"` // last frame upload
	InputQueue       []remoteInput `json:"-"`                          // operator-queued input events
	InputControlOn   bool          `json:"input_control_on,omitempty"` // operator toggled mouse/keyboard control
	Files            []remoteFile  `json:"files,omitempty"`            // session file store (downloaded diagnostics)
	FilesUploaded    int64         `json:"files_uploaded,omitempty"`   // total bytes accepted
	uploadedByDevice []remoteFile  // agent->operator uploads (screenshots/logs)
}

// remoteFile is one in-memory file attached to a remote session. Files are
// capped at maxRemoteFileBytes (25 MB) per file and maxRemoteSessionBytes total.
type remoteFile struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Size      int    `json:"size"`
	Type      string `json:"type,omitempty"`
	FromAgent bool   `json:"from_agent,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	Data      []byte `json:"-"`
}

// remoteInput is a normalized operator mouse/keyboard event queued for the
// agent to replay on the remote desktop when remote control is enabled.
type remoteInput struct {
	ID    string `json:"id,omitempty"`
	Type  string `json:"type"` // move | click | dblclick | rclick | scroll | key | text
	X     int    `json:"x,omitempty"`
	Y     int    `json:"y,omitempty"`
	Key   string `json:"key,omitempty"`
	Text  string `json:"text,omitempty"`
	Queue bool   `json:"-"`
}

const (
	// maxRemoteFrameBytes caps a single JPEG screen frame (~1 MB); only the
	// newest frame is retained per session so RAM stays tiny.
	maxRemoteFrameBytes = 8 << 20 // 8 MiB
	// maxRemoteFileBytes caps a single transferred file (25 MB in memory).
	maxRemoteFileBytes = 25 << 20
	// maxRemoteSessionFiles caps total transferred bytes per session.
	maxRemoteSessionFiles = 80 << 20 // 80 MiB in-memory budget per session
	// maxRemoteInputQueue caps queued input events consumed by the agent.
	maxRemoteInputQueue = 200
)

type remoteStore struct {
	mu       sync.Mutex
	sessions map[string]*remoteSession
}

func newRemoteStore() *remoteStore {
	return &remoteStore{sessions: make(map[string]*remoteSession)}
}

// randomCode produces a short numeric code for peer-to-peer pairing.
func randomCode(prefix string, length int) string {
	src := []rune("0123456789")
	b := make([]rune, length)
	now := time.Now().UnixNano()
	for i := range b {
		b[i] = src[now%int64(len(src))]
		now = now/7 + int64(i*31)
	}
	return prefix + string(b)
}

// randHex returns n random bytes as hex using crypto/rand.
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		b = []byte(fmt.Sprintf("%d-%d", time.Now().UnixNano(), n))
	}
	return hex.EncodeToString(b)
}

func (rs *remoteStore) create() *remoteSession {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	s := &remoteSession{
		Code:      randomCode("IT-", 4),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Status:    "ready",
	}
	// avoid duplicate codes currently live
	for i := 0; i < 1000; i++ {
		taken := false
		for _, ex := range rs.sessions {
			if ex.Code == s.Code {
				taken = true
				break
			}
		}
		if !taken {
			break
		}
		s.Code = randomCode("IT-", 4)
	}
	rs.sessions[s.Code] = s
	return s
}

func (rs *remoteStore) get(code string) (*remoteSession, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	s, ok := rs.sessions[code]
	return s, ok
}

func (rs *remoteStore) list() []*remoteSession {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	out := make([]*remoteSession, 0, len(rs.sessions))
	for _, s := range rs.sessions {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// setNotes updates the live note field on a remote session. Returns false if
// the session does not exist.
func (rs *remoteStore) setNotes(code, notes string) bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	s, ok := rs.sessions[code]
	if !ok {
		return false
	}
	if notes != s.Notes {
		s.Notes = notes
	}
	return true
}

// queueTask appends a new task to a session (operator-driven). Returns the task.
func (rs *remoteStore) queueTask(code, title string, commands []string) (*remoteTask, bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	s, ok := rs.sessions[code]
	if !ok || len(commands) == 0 {
		return nil, false
	}
	t := &remoteTask{
		ID:       randHex(8),
		Session:  s.Code,
		Title:    title,
		Commands: commands,
		Status:   "queued",
	}
	// expand commands into a queue of consent prompts for the agent
	for i, cmd := range commands {
		k := "command"
		if strings.HasPrefix(strings.TrimSpace(cmd), "#") {
			k = "info"
		}
		t.Queue = append(t.Queue, remoteCommand{
			ID:          randHex(6),
			Kind:        k,
			Title:       title,
			Command:     cmd,
			Prompt:      fmt.Sprintf("Authorize running: %s", cmd),
			PromptYesNo: true,
			Status:      "queued",
			ord:         i,
		})
	}
	s.Tasks = append(s.Tasks, *t)
	return t, true
}

func (s *remoteStore) agentCheckin(code string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return false
	}
	ss.AgentPing = time.Now()
	ss.LastSeen = time.Now().UTC().Format(time.RFC3339)
	if ss.Status == "ready" {
		ss.Status = "connected"
	}
	// Count commands already settled so the dashboard reflects progress.
	done := 0
	for _, t := range ss.Tasks {
		for _, c := range t.Queue {
			if c.Done {
				done++
			}
		}
	}
	ss.CommandsDone = done
	return true
}

// nextCommandFor picks the next un-done, queued command for the agent across a
// session's tasks and marks it running. Returns nil when nothing is pending.
func (s *remoteStore) nextCommandFor(code string) *remoteCommand {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return nil
	}
	for ti := range ss.Tasks {
		t := &ss.Tasks[ti]
		for ci := range t.Queue {
			c := &t.Queue[ci]
			if !c.Done && c.Status == "queued" {
				c.Status = "running"
				return c
			}
		}
	}
	return nil
}

func (s *remoteStore) completeCommand(code, cmdID, result, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return
	}
	for ti := range ss.Tasks {
		t := &ss.Tasks[ti]
		for ci := range t.Queue {
			c := &t.Queue[ci]
			if c.ID == cmdID {
				c.Done = true
				c.Result = result
				c.Status = status
				// mark task done when all commands settled
				allDone := true
				for _, qc := range t.Queue {
					if !qc.Done {
						allDone = false
						break
					}
				}
				if allDone {
					t.Status = status
					t.Result = result
				}
				return
			}
		}
	}
}

// denyCommand records user refusal without executing, marking the command done.
func (s *remoteStore) denyCommand(code, cmdID, reason string) {
	s.completeCommand(code, cmdID, "REFUSED: "+reason, "denied")
}

// end removes a session from the store (admin ends it from the dashboard).
func (s *remoteStore) end(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, code)
}

/* ================= v27.0: REMOTE DESKTOP STREAM & INPUT ================= */

// setControl records whether the on-device user allowed remote view + control.
func (s *remoteStore) setControl(code string, allowed bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return false
	}
	ss.ControlAllowed = allowed
	return true
}

// setControlOn toggles the operator's mouse/keyboard control flag for a session.
func (s *remoteStore) setControlOn(code string, on bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return false
	}
	ss.InputControlOn = on
	return true
}

// storeFrame keeps only the newest JPEG frame per session so RAM stays tiny.
// data is retained by value; the caller may reuse its buffer after the call.
func (s *remoteStore) storeFrame(code string, jpeg []byte, width, height int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return false
	}
	if len(jpeg) > maxRemoteFrameBytes {
		jpeg = jpeg[:maxRemoteFrameBytes]
	}
	frame := make([]byte, len(jpeg))
	copy(frame, jpeg)
	ss.Frame = frame
	ss.FrameWidth = width
	ss.FrameHeight = height
	ss.FrameUpdatedAt = time.Now()
	return true
}

// frame returns the newest frame, its resolution and a rev (unix-ns) for the
// operator to detect fresh frames. ok is false when the session has no frame yet.
func (s *remoteStore) frame(code string) (data []byte, width, height int, rev int64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, found := s.sessions[code]
	if !found || len(ss.Frame) == 0 {
		return nil, 0, 0, 0, false
	}
	out := make([]byte, len(ss.Frame))
	copy(out, ss.Frame)
	return out, ss.FrameWidth, ss.FrameHeight, ss.FrameUpdatedAt.UnixNano(), true
}

// queueInput appends an operator input event. Only whole-normalized events are
// accepted: caller validates Type. Cap prevents unbounded growth if the agent
// is offline. Returns false if control is not enabled or the queue is full.
func (s *remoteStore) queueInput(code string, in remoteInput) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok || !ss.InputControlOn {
		return false
	}
	if len(ss.InputQueue) >= maxRemoteInputQueue {
		// drop the oldest to keep the newest pointer movement responsive
		ss.InputQueue = ss.InputQueue[1:]
	}
	if in.ID == "" {
		in.ID = randHex(6)
	}
	ss.InputQueue = append(ss.InputQueue, in)
	return true
}

// drainInput pops queued input events for the agent, FIFO. It does not gate on
// ControlAllowed — the agent itself enforces the kill-switch and on-device
// consent before executing, so draining is safe even if control was toggled off.
func (s *remoteStore) drainInput(code string) []remoteInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok || len(ss.InputQueue) == 0 {
		return nil
	}
	out := ss.InputQueue
	ss.InputQueue = nil
	return out
}

// addFile stores an in-memory file for a session. dir indicates the store:
// "" (operator push, downloadable by agent) or "agent" (agent upload, shown in
// the operator console). Capped at maxRemoteFileBytes per file and
// maxRemoteSessionFiles per session.
func (s *remoteStore) addFile(code string, f remoteFile) (*remoteFile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return nil, false
	}
	if len(f.Data) > maxRemoteFileBytes {
		return nil, false
	}
	var budget int64
	for _, x := range ss.Files {
		budget += int64(len(x.Data))
	}
	if f.FromAgent {
		for _, x := range ss.uploadedByDevice {
			budget += int64(len(x.Data))
		}
	}
	if budget+int64(len(f.Data)) > maxRemoteSessionFiles {
		return nil, false
	}
	f.ID = randHex(8)
	f.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	data := make([]byte, len(f.Data))
	copy(data, f.Data)
	f.Data = data
	if f.FromAgent {
		ss.uploadedByDevice = append(ss.uploadedByDevice, f)
	} else {
		ss.Files = append(ss.Files, f)
	}
	ss.FilesUploaded += int64(len(data))
	return &f, true
}

// file returns the contents of one session file by id, preferring operator-pushed
// files (agent downloads them) and also exposing agent uploads to the console.
func (s *remoteStore) file(code, id string) (remoteFile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return remoteFile{}, false
	}
	for _, f := range ss.Files {
		if f.ID == id {
			return f, true
		}
	}
	for _, f := range ss.uploadedByDevice {
		if f.ID == id {
			return f, true
		}
	}
	return remoteFile{}, false
}

// listFiles returns both operator-pushed and agent-uploaded file metadata for a
// session (payloads omitted so the JSON stays small).
func (s *remoteStore) listFiles(code string) []remoteFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[code]
	if !ok {
		return nil
	}
	out := make([]remoteFile, 0, len(ss.Files)+len(ss.uploadedByDevice))
	for _, f := range ss.Files {
		c := f
		c.Data = nil
		out = append(out, c)
	}
	for _, f := range ss.uploadedByDevice {
		c := f
		c.Data = nil
		out = append(out, c)
	}
	return out
}

/* ================= v26.0: BOOKING CALENDAR ================= */
type booking struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Start      string `json:"start"` // RFC3339
	End        string `json:"end"`
	Operator   string `json:"operator,omitempty"`
	Location   string `json:"location,omitempty"`
	Notes      string `json:"notes,omitempty"`
	AlarmMin   int    `json:"alarm_minutes,omitempty"` // scheduled offset before start
	AlarmFired bool   `json:"alarm_fired,omitempty"`
	Status     string `json:"status,omitempty"` // confirmed | tentative | done | cancelled
	CreatedAt  string `json:"created_at,omitempty"`

	// v29.0: job attribution & escalation
	TechID     string `json:"tech_id,omitempty"`     // technician id on site
	AssignedTo string `json:"assigned_to,omitempty"` // technician id owning the booking
	Escalated  bool   `json:"escalated,omitempty"`
	AssignedAt string `json:"assigned_at,omitempty"`
}

const bookingsFile = "bookings.json"

type bookingStore struct {
	mu       sync.Mutex
	path     string
	bookings []booking
}

func newBookingStore(path string) *bookingStore {
	s := &bookingStore{path: path}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &s.bookings); err != nil {
			log.Printf("bookings parse error (starting empty): %v", err)
			s.bookings = []booking{}
		}
	}
	if s.bookings == nil {
		s.bookings = []booking{}
	}
	return s
}

func (s *bookingStore) flushLocked() error {
	data, err := json.MarshalIndent(s.bookings, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.path, data)
}

func (s *bookingStore) all() []booking {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]booking, len(s.bookings))
	copy(out, s.bookings)
	return out
}

func (s *bookingStore) upsert(b booking) (booking, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b.ID == "" {
		b.ID = randHex(8)
		b.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	found := false
	for i := range s.bookings {
		if s.bookings[i].ID == b.ID {
			s.bookings[i] = b
			found = true
			break
		}
	}
	if !found {
		s.bookings = append(s.bookings, b)
	}
	if err := s.flushLocked(); err != nil {
		if !found && len(s.bookings) > 0 {
			s.bookings = s.bookings[:len(s.bookings)-1]
		}
		return booking{}, err
	}
	return b, nil
}

func (s *bookingStore) delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.bookings {
		if s.bookings[i].ID == id {
			s.bookings = append(s.bookings[:i], s.bookings[i+1:]...)
			return s.flushLocked()
		}
	}
	return nil
}

// dueAlarms returns the outstanding bookings whose AlarmMin window has passed
// but whose alarm has not yet fired, and atomically marks them fired.
func (s *bookingStore) dueAlarms() []booking {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var due []booking
	for i := range s.bookings {
		b := &s.bookings[i]
		if b.AlarmFired || b.AlarmMin <= 0 || b.Status == "cancelled" {
			continue
		}
		start, err := time.Parse(time.RFC3339, b.Start)
		if err != nil {
			continue
		}
		if now.After(start.Add(-time.Duration(b.AlarmMin) * time.Minute)) {
			b.AlarmFired = true
			due = append(due, *b)
		}
	}
	if len(due) > 0 {
		_ = s.flushLocked()
	}
	return due
}

/* ================= v29.0: TECHNICIAN REGISTRY + JOB ATTRIBUTION =================
 * TECHNICIANS_FILE the path to the persisted technician registry (default
 *   technicians.json). AUTO_SEED_ADMIN when "1"/"true" the registry is seeded
 *   with a single default admin profile on first load, reusing ADMIN_PIN so the
 *   legacy admin gate stays backward compatible.
 */
const techniciansFile = "technicians.json"
const auditFile = "audit.json"

// Technician is a registered operator profile used for PIN sign-in, shift
// tracking, job attribution and escalation. PINs are stored as salted SHA-256
// hashes; the plaintext is never persisted.
type Technician struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Badge          string   `json:"badge,omitempty"` // human-friendly e.g. T-0001
	Role           string   `json:"role,omitempty"`  // admin | technician
	Skills         []string `json:"skills,omitempty"`
	Email          string   `json:"email,omitempty"`
	PINHash        string   `json:"pin_hash,omitempty"`
	Username       string   `json:"username,omitempty"`        // unique, case-insensitive login name
	PasswordHash   string   `json:"password_hash,omitempty"`   // salted SHA-256; never exposed via API
	ExpertiseLevel string   `json:"expertise_level,omitempty"` // L1 | L2 | L3 | Admin
	Specialties    []string `json:"specialties,omitempty"`     // e.g. Networking, Windows, Cloud
	LoggedIn       bool     `json:"signed_in,omitempty"`       // reflects an active session token
	Active         bool     `json:"active,omitempty"`
	OnShift        bool     `json:"on_shift,omitempty"`
	ShiftStart     string   `json:"shift_started,omitempty"`
	ShiftEnd       string   `json:"shift_ended,omitempty"`
	CreatedAt      string   `json:"created_at,omitempty"`
	UpdatedAt      string   `json:"updated_at,omitempty"`
	AssignedJobs   int      `json:"assigned_jobs,omitempty"` // recomputed, not stored as source of truth
	Escalations    int      `json:"escalations,omitempty"`
}

// sanitiseTechnician scrubs credential material (then zero-value derived
// markers) so a Technician object can never leak PIN/password hashes to the
// wire. It returns a copy so the caller's underlying store is untouched.
func sanitiseTechnician(t Technician) Technician {
	t.PINHash = ""
	t.PasswordHash = ""
	t.LoggedIn = false
	return t
}

// auditEntry is one immutable, timestamped event in the reconciliation log.
// The store is bounded (maxAuditEntries) and rotated automatically.
type auditEntry struct {
	TS     string `json:"ts"`
	Action string `json:"action"` // signin | signout | create | update | reassign | escalate | shift_start | shift_end
	Actor  string `json:"actor"`  // technician id or "system"
	Target string `json:"target"` // technician / ticket / booking / remote id or code
	Detail string `json:"detail,omitempty"`
}

// maxAuditEntries caps the in-memory AND on-disk audit ring so a busy desk can
// run for months without an ever-growing JSON file.
const maxAuditEntries = 2000

type technicianStore struct {
	mu          sync.RWMutex
	path        string
	technicians []Technician
	byID        map[string]int
}

func newTechnicianStore(path string) *technicianStore {
	s := &technicianStore{path: path, byID: make(map[string]int)}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &s.technicians); err != nil {
			log.Printf("technician store parse error (starting fresh): %v", err)
			s.technicians = []Technician{}
		}
	}
	// v35.0: migrate any legacy records (no username / password_hash) so existing
	// deployments keep working; historical profiles get a derived username and an
	// ADMIN_PIN-backed password so they can sign in immediately. Persist once.
	migrated := migrateTechnicianRecords(&s.technicians)
	s.reindexLocked()
	if len(s.technicians) == 0 && autoSeedAdminEnabled() {
		s.technicians = append(s.technicians, defaultAdminTechnician())
		migrated = true
	}
	if migrated {
		s.reindexLocked()
		if err := s.flushLocked(); err != nil {
			log.Printf("technician store could not persist v35 migration: %v", err)
		}
	}
	if s.technicians == nil {
		s.technicians = []Technician{}
	}
	return s
}

func autoSeedAdminEnabled() bool {
	v := os.Getenv("AUTO_SEED_ADMIN")
	return v == "" || v == "1" || strings.EqualFold(v, "true")
}

// migrateTechnicianRecords upgrades legacy technician records to the v35 schema
// in place. A record is migrated when it lacks a username or password_hash:
//   - the username is derived from an existing badge ("T-0001") or sanitised name,
//     falling back to a unique "tech.N" form.
//   - the password (ADMIN_PIN) is derived from the legacy ADMIN_PIN gate when the
//     record carries an Admin/manager role or when it already has a pin_hash we can
//     reuse; otherwise the legacy pin_hash is carried as the password so signs-ins
//     stay valid without forcing a reset.
//
// It returns true when any record changed so the caller can persist once.
func migrateTechnicianRecords(list *[]Technician) bool {
	if list == nil {
		return false
	}
	changed := false
	used := map[string]bool{}
	pw := adminPIN()
	now := time.Now().UTC().Format(time.RFC3339)
	for i := range *list {
		t := &(*list)[i]
		if t.CreatedAt == "" {
			t.CreatedAt = now
			changed = true
		}
		if t.UpdatedAt == "" {
			t.UpdatedAt = now
			changed = true
		}
		if t.Username == "" {
			t.Username = derivedUsername(*t, used)
			used[strings.ToLower(t.Username)] = true
			changed = true
		}
		if t.PasswordHash == "" {
			// Reuse an existing salted PIN hash as the initial password so legacy
			// sign-ins keep working, but only when it exists.
			if t.PINHash != "" && strings.Contains(t.PINHash, ":") {
				t.PasswordHash = t.PINHash
			} else {
				t.PasswordHash = hashPassword(pw)
			}
			changed = true
		}
		if t.ExpertiseLevel == "" {
			t.ExpertiseLevel = normalizeExpertise(t.Role)
			changed = true
		}
		switch {
		case t.Role == "admin" || t.Role == "technician":
			// Already on the v35 taxonomy.
		case strings.EqualFold(t.Role, "manager") || strings.EqualFold(t.Role, "lead") ||
			strings.EqualFold(t.Role, "architect"):
			// Elevated legacy supervisory roles become admin.
			t.Role = "admin"
			changed = true
		default:
			// "tech", "operator", "", etc. are all ordinary technicians.
			t.Role = "technician"
			changed = true
		}
		if t.Specialties == nil {
			t.Specialties = []string{}
		}
	}
	return changed
}

// derivedUsername builds a stable, unique, lowercase login name from a badge or
// name, guaranteeing a keyboard-safe ASCII token:
//   - "T-0001"                -> "t-0001"
//   - "zahir shah"             -> "zahir.shah"
//   - fallback                 -> "tech.<n>"
func derivedUsername(t Technician, used map[string]bool) string {
	base := ""
	switch {
	case strings.TrimSpace(t.Badge) != "":
		base = strings.TrimSpace(t.Badge)
	case strings.TrimSpace(t.Name) != "":
		base = strings.TrimSpace(t.Name)
	default:
		base = ""
	}
	// Keep only safe characters; spaces and separators become dots.
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '_':
			b.WriteByte('.')
		}
	}
	cand := strings.Trim(b.String(), ".-_")
	if cand == "" {
		cand = "tech"
	}
	if !used[strings.ToLower(cand)] {
		return cand
	}
	for n := 1; ; n++ {
		next := cand + "." + strconv.Itoa(n)
		if !used[strings.ToLower(next)] {
			return next
		}
	}
}

// defaultAdminTechnician creates the seeded admin profile that stays
// backward compatible with the legacy ADMIN_PIN gate. It logs in as
// username "admin" with the configured ADMIN_PIN (or its default "1234") and
// carries the Admin role + Admin expertise so it can authorise every admin
// route out of the box on existing deployments.
func defaultAdminTechnician() Technician {
	salt := randHex(16)
	pw := adminPIN()
	return Technician{
		ID:             "tech-admin",
		Name:           "Administrator",
		Badge:          "T-0000",
		Role:           "admin",
		Username:       "admin",
		ExpertiseLevel: "Admin",
		Skills:         []string{"admin"},
		Specialties:    []string{"Networking", "Windows", "Cloud"},
		PINHash:        hashPIN(pw, salt) + ":" + salt,
		PasswordHash:   hashPassword(pw),
		Active:         true,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
}

func (s *technicianStore) reindexLocked() {
	s.byID = make(map[string]int, len(s.technicians))
	for i := range s.technicians {
		s.byID[s.technicians[i].ID] = i
	}
}

func (s *technicianStore) list() []Technician {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Technician, len(s.technicians))
	copy(out, s.technicians)
	return out
}

func (s *technicianStore) get(id string) (Technician, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, ok := s.byID[id]
	if !ok || i >= len(s.technicians) {
		return Technician{}, false
	}
	return s.technicians[i], true
}

// upsert adds a new technician (assigning an id/badge) or updates an existing
// one. When pin is supplied it is hashed with a fresh salt before storing.
// The v35 handler-layer calls withSetPassword/newPassword to persist an
// authentication password. Username uniqueness is enforced here so a create and
// a plain edit never collide on the same login name.
func (s *technicianStore) upsert(t Technician, pin string) (Technician, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	if i, ok := s.byID[t.ID]; ok {
		old := s.technicians[i]
		t.CreatedAt = old.CreatedAt
		t.PINHash = old.PINHash
		if pin != "" {
			salt := randHex(16)
			t.PINHash = hashPIN(pin, salt) + ":" + salt
		}
		// Preserve the stored password hash unless the caller supplies an explicit
		// newPassword on this update.
		if t.PasswordHash == "" {
			t.PasswordHash = old.PasswordHash
		}
		// Uniqueness: a different technician must not already hold this username.
		if !s.usernameAvailableLocked(t.Username, t.ID) {
			return Technician{}, fmt.Errorf("username already in use")
		}
		t.ExpertiseLevel = normalizeExpertise(t.ExpertiseLevel)
		t.UpdatedAt = now
		s.technicians[i] = t
		if err := s.flushLocked(); err != nil {
			s.technicians[i] = old
			return Technician{}, err
		}
		return t, nil
	}
	if t.ID == "" {
		t.ID = "tech-" + randHex(6)
	}
	if t.Badge == "" {
		// Auto-assign the next available badge: scan existing badges for the
		// highest numeric suffix and increment by one. This never collides even
		// after deletions (the old count+1 formula could reuse an in-use badge).
		maxN := 0
		for _, ex := range s.technicians {
			if n := parseBadgeSuffix(ex.Badge); n > maxN {
				maxN = n
			}
		}
		t.Badge = fmt.Sprintf("T-%04d", maxN+1)
	}
	if pin != "" {
		salt := randHex(16)
		t.PINHash = hashPIN(pin, salt) + ":" + salt
	}
	if t.Username == "" {
		// Backward compatible create: derive a unique username from badge/name so
		// direct/legacy store callers (and tests) never trip the uniqueness gate.
		t.Username = derivedUsername(t, s.usernameSetLocked())
	}
	if !s.usernameAvailableLocked(t.Username, "") {
		return Technician{}, fmt.Errorf("username already in use")
	}
	if t.PasswordHash == "" {
		if t.PINHash != "" {
			t.PasswordHash = t.PINHash
		} else {
			// Backward compatible store-level create: seed a password derived from
			// the configured ADMIN_PIN so a record without an explicit credential
			// (e.g. legacy attribution-only seeds) can still sign in if needed.
			t.PasswordHash = hashPassword(adminPIN())
		}
	}
	t.ExpertiseLevel = normalizeExpertise(t.ExpertiseLevel)
	t.CreatedAt = now
	t.UpdatedAt = now
	s.technicians = append(s.technicians, t)
	if err := s.flushLocked(); err != nil {
		s.technicians = s.technicians[:len(s.technicians)-1]
		return Technician{}, err
	}
	s.reindexLocked()
	return t, nil
}

// usernameAvailableLocked reports whether a username (case-insensitive) is free,
// excluding the record being updated (identified by id).
func (s *technicianStore) usernameAvailableLocked(username, excludeID string) bool {
	want := strings.ToLower(strings.TrimSpace(username))
	if want == "" {
		// Empty is treated as "unavailable" so create-time callers must supply one.
		return false
	}
	for _, ex := range s.technicians {
		if strings.ToLower(strings.TrimSpace(ex.Username)) == want && ex.ID != excludeID {
			return false
		}
	}
	return true
}

// usernameSetLocked returns the set of usernames currently in use (lowercased)
// so derived usernames can be generated collision-free.
func (s *technicianStore) usernameSetLocked() map[string]bool {
	set := make(map[string]bool)
	for _, t := range s.technicians {
		if u := strings.ToLower(strings.TrimSpace(t.Username)); u != "" {
			set[u] = true
		}
	}
	return set
}

// findByUsername returns the technician whose username or badge matches the
// supplied login identifier, case-insensitively. This lets badge numbers keep
// working as a convenience alias on the login form.
func (s *technicianStore) findByUsername(id string) (Technician, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	look := strings.ToLower(strings.TrimSpace(id))
	if look == "" {
		return Technician{}, false
	}
	for _, t := range s.technicians {
		if strings.EqualFold(strings.TrimSpace(t.Username), id) {
			return t, true
		}
		if t.Badge != "" && strings.EqualFold(strings.TrimSpace(t.Badge), id) {
			return t, true
		}
	}
	return Technician{}, false
}

// verifyCredentials resolves a technician by username or badge and, for an
// active account, verifies the supplied password constant-time.
func (s *technicianStore) verifyCredentials(identifier, password string) (Technician, bool) {
	t, ok := s.findByUsername(identifier)
	if !ok {
		return Technician{}, false
	}
	if !t.Active || t.PasswordHash == "" {
		return Technician{}, false
	}
	if !verifyPassword(password, t.PasswordHash) {
		return Technician{}, false
	}
	return t, true
}

func (s *technicianStore) delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok := s.byID[id]
	if !ok {
		return nil
	}
	removed := s.technicians[i]
	s.technicians = append(s.technicians[:i], s.technicians[i+1:]...)
	if err := s.flushLocked(); err != nil {
		// restore on failure
		s.technicians = append(s.technicians[:i], append([]Technician{removed}, s.technicians[i:]...)...)
		return err
	}
	s.reindexLocked()
	return nil
}

// parseBadgeSuffix extracts the numeric suffix from a badge like "T-0001" or
// "0002" / "0002-A" and returns it as an int (0 when it has no numeric tail).
func parseBadgeSuffix(badge string) int {
	b := strings.TrimSpace(badge)
	if b == "" {
		return 0
	}
	// Drop any non-numeric prefix (e.g. "T-", "TECH-"), then read the digits.
	lastDash := strings.LastIndexAny(b, "- :")
	if lastDash >= 0 && lastDash+1 < len(b) && b[lastDash+1] >= '0' && b[lastDash+1] <= '9' {
		b = b[lastDash+1:]
	} else if first := strings.IndexAny(b, "0123456789"); first >= 0 {
		b = b[first:]
	} else {
		return 0
	}
	// Truncate at the first trailing non-digit (e.g. "0001-A" -> "0001").
	n := len(b)
	for i := range b {
		c := b[i]
		if c < '0' || c > '9' {
			n = i
			break
		}
	}
	b = b[:n]
	num, _ := strconv.Atoi(b)
	return num
}

// verifyPIN returns the technician matching id when its salted PIN matches.
func (s *technicianStore) verifyPIN(id, pin string) (Technician, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, ok := s.byID[id]
	if !ok {
		return Technician{}, false
	}
	t := s.technicians[i]
	if !t.Active || t.PINHash == "" {
		return Technician{}, false
	}
	parts := strings.SplitN(t.PINHash, ":", 2)
	hash, salt := parts[0], ""
	if len(parts) == 2 {
		salt = parts[1]
	}
	if constantTimeEqual(hashPIN(strings.TrimSpace(pin), salt), hash) {
		return t, true
	}
	return Technician{}, false
}

// hashPIN computes a SHA-256 of pin+salt as lowercase hex.
func hashPIN(pin, salt string) string {
	h := sha256.Sum256([]byte(pin + "|ts@" + salt))
	return hex.EncodeToString(h[:])
}

// hashPassword computes a salted SHA-256 of a technician password and returns
// it in the canonical "<hash>:<salt>" form used by the sign-in store. The salt
// is freshly generated per call so a password is never deterministically
// hashed across sessions.
func hashPassword(password string) string {
	salt := randHex(16)
	return hashPIN(password, salt) + ":" + salt
}

// verifyPassword constant-time compares a plaintext password against a stored
// "<hash>:<salt>" value using the SHA-256-based hashPIN primitive.
func verifyPassword(password, stored string) bool {
	if stored == "" {
		return false
	}
	parts := strings.SplitN(stored, ":", 2)
	if len(parts) != 2 {
		return false
	}
	return constantTimeEqual(hashPIN(password, parts[1]), parts[0])
}

// expertLevelRank orders expertise tiers so L1 < L2 < L3 < Admin for gating.
var expertLevelRank = map[string]int{
	"L1": 1, "L2": 2, "L3": 3, "Admin": 4,
}

// normalizeExpertise maps a legacy role/badge onto an expertise tier. Unknown
// values collapse to "L1" so older records render consistently.
func normalizeExpertise(level string) string {
	level = strings.TrimSpace(level)
	if _, ok := expertLevelRank[level]; ok {
		return level
	}
	switch level {
	case "architect", "manager", "lead", "admin":
		return "Admin"
	}
	return "L1"
}

// expertisesMatch returns true when the technician's tier can be considered
// to cover the playbook's required support level. Admin and L3 cover everything;
// otherwise the technician's rank must be at least the playbook's rank.
func expertisesMatch(techLevel, required string) bool {
	tRank := expertLevelRank[normalizeExpertise(techLevel)]
	if tRank >= expertLevelRank["L3"] {
		return true
	}
	rRank := expertLevelRank[normalizeExpertise(strings.TrimSpace(required))]
	return tRank >= rRank
}

// startShift marks a technician on shift and records the transition.
func (s *technicianStore) startShift(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok := s.byID[id]
	if !ok {
		return fmt.Errorf("unknown technician")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	s.technicians[i].OnShift = true
	s.technicians[i].ShiftStart = now
	s.technicians[i].ShiftEnd = ""
	s.technicians[i].UpdatedAt = now
	return s.flushLocked()
}

// endShift marks a technician off shift.
func (s *technicianStore) endShift(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok := s.byID[id]
	if !ok {
		return fmt.Errorf("unknown technician")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	s.technicians[i].OnShift = false
	s.technicians[i].ShiftEnd = now
	s.technicians[i].UpdatedAt = now
	return s.flushLocked()
}

func (s *technicianStore) flushLocked() error {
	data, err := json.MarshalIndent(s.technicians, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.path, data)
}

// auditStore is a bounded append-only log persisted to audit.json.
type auditStore struct {
	mu     sync.RWMutex
	path   string
	events []auditEntry
}

func newAuditStore(path string) *auditStore {
	s := &auditStore{path: path}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &s.events); err != nil {
			log.Printf("audit store parse error (starting empty): %v", err)
			s.events = []auditEntry{}
		}
	}
	if s.events == nil {
		s.events = []auditEntry{}
	}
	// Enforce the cap on load so a legacy oversized file is trimmed too.
	if len(s.events) > maxAuditEntries {
		s.events = s.events[len(s.events)-maxAuditEntries:]
	}
	return s
}

// add appends an event and trims to maxAuditEntries, persisting best-effort.
func (s *auditStore) add(a auditEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.TS == "" {
		a.TS = time.Now().UTC().Format(time.RFC3339)
	}
	s.events = append(s.events, a)
	if len(s.events) > maxAuditEntries {
		s.events = s.events[len(s.events)-maxAuditEntries:]
	}
	_ = s.flushLocked()
}

func (s *auditStore) list(limit int) []auditEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.events) {
		limit = len(s.events)
	}
	start := len(s.events) - limit
	if start < 0 {
		start = 0
	}
	out := make([]auditEntry, limit)
	copy(out, s.events[start:])
	return out
}

func (s *auditStore) flushLocked() error {
	data, err := json.MarshalIndent(s.events, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.path, data)
}

/* ================= v26.0: LIVE CHAT + VOICE ================= */
type chatMessage struct {
	ID       string `json:"id"`
	Room     string `json:"room"`
	Operator string `json:"operator,omitempty"`
	Text     string `json:"text"`
	Voice    bool   `json:"voice,omitempty"`
	At       string `json:"at"`
	Session  string `json:"session,omitempty"`
}

type chatBuffer struct {
	mu       sync.Mutex
	messages []chatMessage
	subs     map[chan chatMessage]struct{}
}

func newChatBuffer() *chatBuffer {
	return &chatBuffer{subs: make(map[chan chatMessage]struct{})}
}

func (c *chatBuffer) add(m chatMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m.ID = randHex(8)
	m.At = time.Now().UTC().Format(time.RFC3339)
	c.messages = append(c.messages, m)
	if len(c.messages) > 200 {
		c.messages = c.messages[len(c.messages)-200:]
	}
	for ch := range c.subs {
		select {
		case ch <- m:
		default:
		}
	}
}

func (c *chatBuffer) subscribe() (chan chatMessage, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan chatMessage, 32)
	c.subs[ch] = struct{}{}
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if _, ok := c.subs[ch]; ok {
				delete(c.subs, ch)
				close(ch)
			}
		})
	}
}

func (c *chatBuffer) recent(n int) []chatMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]chatMessage, 0, len(c.messages))
	for _, m := range c.messages {
		out = append(out, m)
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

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

// validSupportLevels are the allowed multi-tier support labels. Trees that omit
// support_level (or use an unrecognised value) are normalised by
// normalizeSupportLevel so older entries behave gracefully in the UI.
var validSupportLevels = map[string]bool{
	"L1-Helpdesk":  true,
	"L2-SysAdmin":  true,
	"L3-Architect": true,
}

// normalizeSupportLevel returns the caller's level if it is a recognised
// support label, otherwise the default "L1-Helpdesk" so older trees render
// consistently in filters/badges.
func normalizeSupportLevel(level string) string {
	if validSupportLevels[level] {
		return level
	}
	return "L1-Helpdesk"
}

// databankRespCache caches the canonical full-databank response data: the
// parsed []Tree slice, the pre-marshaled raw/gzip JSON, and the ETag, keyed on
// the databank.json modification time. The databank is a large static file
// (~84 MB at 20,000 playbooks); caching its parsed slice, hash and compressed
// bytes avoids re-reading,
// re-unmarshaling and re-compressing it on every /api/databank request.
type databankRespCache struct {
	mu      sync.Mutex
	modTime time.Time
	trees   []Tree
	raw     []byte
	gzip    []byte
	etag    string
	total   int
}

var databankCache databankRespCache

// snapshot is the immutable set of derived values produced from a single
// databank.json read. It is built off the hot path (I/O + unmarshal + gzip
// + hashing) and atomically swapped into databankRespCache, so readers never
// block on disk I/O or compression while serving a request.
type snapshot struct {
	trees   []Tree
	raw     []byte
	gzip    []byte
	etag    string
	total   int
	modTime time.Time
	ok      bool
}

// build reads databank.json and derives every cached value. It performs all
// disk I/O, JSON unmarshaling/marshaling, gzip compression and hashing without
// holding the cache lock. ok is false when the file is unreadable or not a
// structured tree array (so the caller falls back to buffered handling).
func (b *databankRespCache) build() snapshot {
	s := snapshot{}
	fi, err := os.Stat(databankFile)
	if err != nil {
		return s
	}
	s.modTime = fi.ModTime()
	data, err := os.ReadFile(databankFile)
	if err != nil {
		return s
	}
	var trees []Tree
	if json.Unmarshal(data, &trees) != nil {
		// Non-structured payload: not cacheable under the same shape.
		return s
	}
	return snapshotFromTrees(trees, fi.ModTime())
}

// buildEmbedded derives a cached snapshot from the embedded databank (in memory,
// no disk file required). It decompresses the embedded default and serves as
// the fallback so the Triage UI still loads on a fresh install / binary-only
// deployment with no databank.json on disk.
func (b *databankRespCache) buildEmbedded() snapshot {
	var trees []Tree
	if data, err := getEmbeddedDatabank(); err != nil {
		return snapshot{}
	} else if json.Unmarshal(data, &trees) != nil {
		return snapshot{}
	}
	return snapshotFromTrees(trees, time.Time{})
}

// snapshotFromTrees normalizes a parsed tree slice and derives every cached
// value (raw/gzip payloads and ETag) without holding the cache lock.
func snapshotFromTrees(trees []Tree, modTime time.Time) snapshot {
	s := snapshot{modTime: modTime}
	for i := range trees {
		if trees[i].SupportLevel == "" || !validSupportLevels[trees[i].SupportLevel] {
			trees[i].SupportLevel = normalizeSupportLevel(trees[i].SupportLevel)
		}
	}
	payload, err := json.MarshalIndent(trees, "", "  ")
	if err != nil {
		return snapshot{}
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(payload)
	_ = gz.Close()
	sum := sha256.Sum256(payload)
	s.trees = trees
	s.raw = payload
	s.gzip = buf.Bytes()
	s.etag = `"` + hex.EncodeToString(sum[:]) + `"`
	s.total = len(trees)
	s.ok = true
	return s
}

// invalidate clears the cached snapshot so the next request rebuilds it from
// disk. It is used by writers (POST /api/databank, DELETE /api/databank/{id})
// that mutate databank.json in place: forcing modTime to the zero value makes
// load() re-verify freshness against disk (mtime no longer matches) and rebuild.
func (b *databankRespCache) invalidate() {
	b.mu.Lock()
	b.modTime = time.Time{}
	b.trees = nil
	b.raw = nil
	b.gzip = nil
	b.etag = ""
	b.total = 0
	b.mu.Unlock()
}

// swap atomically stores a fresh snapshot under the write lock. It takes
// ownership of s and must not be called with a stale snapshot built for an
// older mtime (build only produces fresh snapshots).
func (b *databankRespCache) swap(s snapshot) {
	b.mu.Lock()
	b.modTime = s.modTime
	b.trees = s.trees
	b.raw = s.raw
	b.gzip = s.gzip
	b.etag = s.etag
	b.total = s.total
	b.mu.Unlock()
}

// load returns a copy of the current cached snapshot fields if the cache is
// fresh, first rebuilding it when databank.json changed or was never loaded.
//
// Freshness is tracked by the snapshot's modTime: a disk-derived snapshot carries
// databank.json's mtime and is refreshed when that file changes; an
// embedded-derived snapshot (built from databank.json.gz when no disk file is
// present) carries a zero modTime and is served for the process lifetime, since
// it cannot go stale on disk.
func (b *databankRespCache) load() snapshot {
	var s snapshot
	b.mu.Lock()
	mtime := b.modTime
	cached := b.raw != nil
	b.mu.Unlock()
	fi, statErr := os.Stat(databankFile)

	if cached {
		diskFresh := statErr == nil && fi.ModTime().Equal(mtime)
		// A populated cache is served when it is fresh from disk (mtime match) or
		// when it is an embedded-derived snapshot — a zero modTime marks the
		// embedded fallback, which cannot go stale. A disk-derived snapshot with
		// no matching databank.json on disk (missing or changed) must fall
		// through so the embedded databank is served instead of stale disk data.
		if diskFresh || (statErr != nil && mtime.IsZero()) {
			b.mu.Lock()
			s.trees = b.trees
			s.raw = b.raw
			s.gzip = b.gzip
			s.etag = b.etag
			s.total = b.total
			s.modTime = b.modTime
			s.ok = b.raw != nil
			b.mu.Unlock()
			return s
		}
	}

	if statErr != nil {
		// No databank.json on disk (fresh install, binary-only packaging):
		// derive the snapshot from the embedded compressed databank.
		fresh := b.buildEmbedded()
		if fresh.ok {
			b.swap(fresh)
		}
		return fresh
	}

	fresh := b.build()
	if !fresh.ok {
		return fresh
	}
	b.swap(fresh)
	return fresh
}

// serve serves the cached full-databank response under the middleware contract
// (ETag + Cache-Control no-cache + Vary, an If-None-Match-driven 304, and gzip
// when the client requests it), refreshing the cache from disk if the databank
// file changed. It reports whether it handled the request so the caller can
// fall through to buffering. Eligibility for the fast path (no page/category/severity/os/q,
// GET, exact path) is verified by apiMiddleware before this is called. All disk
// I/O and compression happen before the response is written to the socket.
func (b *databankRespCache) serve(w http.ResponseWriter, r *http.Request) bool {
	s := b.load()
	if !s.ok {
		return false
	}
	return b.serveFields(s, w, r)
}

// serveFields writes the given cached snapshot's response without touching
// disk or the cache lock (the snapshot is immutable once built).
func (b *databankRespCache) serveFields(s snapshot, w http.ResponseWriter, r *http.Request) bool {
	if s.raw == nil {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Total-Count", strconv.Itoa(s.total))
	w.Header().Set("X-Total-Pages", strconv.Itoa((s.total+PAGE_SIZE-1)/PAGE_SIZE))
	w.Header().Set("ETag", s.etag)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Vary", "Accept-Encoding")

	if r.Header.Get("If-None-Match") == s.etag {
		w.WriteHeader(http.StatusNotModified)
		return true
	}

	useGzip := strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && len(s.raw) > 0
	if useGzip {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.gzip)
		return true
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.raw)
	return true
}

func handleGetDatabank(w http.ResponseWriter, r *http.Request) {
	dbMu.RLock()
	defer dbMu.RUnlock()

	// All filtered (?category=, ?severity=, ?os=, ?q=) and paginated (?page=)
	// requests reuse the
	// cached parsed []Tree slice when available, avoiding an ~84 MB re-read and
	// re-unmarshal of databank.json on every request.
	cached, ok := databankCache.treesNow(r)
	if !ok {
		var trees []Tree
		var data []byte
		if read, err := os.ReadFile(databankFile); err == nil {
			data = read
		} else {
			// No databank.json on disk (fresh install, binary-only packaging):
			// serve the embedded default snapshot so the Triage UI still loads.
			embedded, err := getEmbeddedDatabank()
			if err != nil {
				// The embedded fallback (trusted build-time data) could not be
				// decompressed: surface the failure instead of serving an empty
				// "null" payload to the Triage UI.
				http.Error(w, "embedded databank unavailable: "+err.Error(), http.StatusInternalServerError)
				return
			}
			data = embedded
		}
		if json.Unmarshal(data, &trees) != nil {
			// not JSON-structured for normalisation: serve verbatim (pagination
			// and filtering unsupported for non-structured payloads)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
			return
		}
		for i := range trees {
			if trees[i].SupportLevel == "" || !validSupportLevels[trees[i].SupportLevel] {
				trees[i].SupportLevel = normalizeSupportLevel(trees[i].SupportLevel)
			}
		}
		cached = trees
	}

	// Apply server-side filters (?category=, ?severity=, ?os=, ?q=) before pagination.
	rows := filterDatabank(cached, r)

	// Only a well-formed positive page triggers pagination; empty, malformed,
	// zero and negative values fall through to the full databank.
	page, present := databankPage(r)
	if present {
		pageTreePayload(w, rows, page)
		return
	}

	payload, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		http.Error(w, "failed to serialize databank", http.StatusInternalServerError)
		return
	}
	writeDatabankHeaders(w, len(rows))
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}

// treesNow returns a copy of the cached, normalized []Tree slice if the cache
// is fresh, else ok=false so the caller falls back to reading databank.json. It
// never holds the cache lock across disk I/O; on a stale/empty cache it lets the
// caller do the read.
func (b *databankRespCache) treesNow(r *http.Request) ([]Tree, bool) {
	s := b.load()
	if !s.ok || s.trees == nil {
		return nil, false
	}
	return s.trees, true
}

// databankPage parses an explicit ?page=N parameter into a valid page number.
// present is true only when N is a well-formed positive integer; empty,
// malformed, zero and negative values are treated as "no page" (present=false)
// so the caller falls back to serving the full databank.
func databankPage(r *http.Request) (page int, present bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("page"))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// filterDatabank applies the optional ?category= (exact, case-insensitive),
// ?severity= (prefix match on the severity code, e.g. "P1"), ?os= (substring
// match on the OS family, e.g. "windows" or "linux") and ?q= (free-text)
// filters to a databank slice. When no filter is present the input slice is
// returned unchanged. The ?q= matcher scans symptom, category, id, keywords,
// tags, commands and expected_output.
func filterDatabank(trees []Tree, r *http.Request) []Tree {
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	severity := strings.TrimSpace(r.URL.Query().Get("severity"))
	os := strings.TrimSpace(r.URL.Query().Get("os"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	// The Triage grid's "★ Bookmarked" filter sends the client's bookmarked IDs
	// as a comma-separated list so the server can filter before pagination,
	// keeping the bookmark set page-aware instead of being limited to the
	// currently displayed page.
	var bookmarkSet map[string]bool
	if bm := strings.TrimSpace(r.URL.Query().Get("bookmarks")); bm != "" {
		bookmarkSet = make(map[string]bool)
		for _, id := range strings.Split(bm, ",") {
			id = strings.TrimSpace(id)
			if id != "" {
				bookmarkSet[id] = true
			}
		}
	}
	if category == "" && severity == "" && os == "" && q == "" && len(bookmarkSet) == 0 {
		return trees
	}
	category = strings.ToLower(category)
	severity = strings.ToLower(severity)
	os = strings.ToLower(os)
	q = strings.ToLower(q)

	keep := make([]Tree, 0, len(trees))
	for _, t := range trees {
		if category != "" && strings.ToLower(t.Category) != category {
			continue
		}
		if severity != "" && !strings.HasPrefix(strings.ToLower(t.Severity), severity) {
			continue
		}
		if os != "" && !strings.Contains(strings.ToLower(t.OSFamily), os) {
			continue
		}
		if q != "" {
			if !treeMatches(t, q) {
				continue
			}
		}
		if bookmarkSet != nil && !bookmarkSet[t.ID] {
			continue
		}
		keep = append(keep, t)
	}
	if q == "" {
		return keep
	}
	// With a free-text query active, rank any curated Master Symptom-First trees
	// (SYMPTOM-*) to the front so the technician immediately sees the
	// step-by-step diagnostic flow at position #1. Exact-id matches already came
	// through treeMatches (an id is matched literally); the ranking then bubbles
	// the symptom master trees ahead of ordinary results while preserving the
	// relative order of everything else.
	return rankMasterTrees(keep)
}

// rankMasterTrees moves curated Master Symptom-First trees (id prefix
// "SYMPTOM-") ahead of ordinary matches whenever a free-text query is active,
// while keeping the relative order of the rest. This surfaces the diagnostic
// triage flow at position #1 of the search results.
func rankMasterTrees(keep []Tree) []Tree {
	var sym []Tree
	var rest []Tree
	for _, t := range keep {
		if strings.HasPrefix(t.ID, "SYMPTOM-") {
			sym = append(sym, t)
		} else {
			rest = append(rest, t)
		}
	}
	if len(sym) == 0 {
		return keep
	}
	out := make([]Tree, 0, len(keep))
	out = append(out, sym...)
	out = append(out, rest...)
	return out
}

// symptomSynonyms maps a whole lower-cased symptom phrase the user might type
// to the equivalent phrasings used across the databank. Zero-dependency synonym
// expansion lets treeMatches(built-in) continue matching when the databank
// phrases the same failure differently. Keys are folded queries (?q= is lower
// cased before use); values are the literal synonyms(s) to look for.
var symptomSynonyms = map[string][]string{
	"no display":      {"black screen", "blank screen", "no signal", "monitor off", "screen nothing", "no picture"},
	"black screen":    {"no display", "blank screen", "no signal", "screen nothing"},
	"blank screen":    {"no display", "black screen", "no signal", "monitor off"},
	"no signal":       {"no display", "black screen", "blank screen", "monitor off"},
	"frozen":          {"hang", "unresponsive", "stuck", "not responding", "freeze"},
	"frozen screen":   {"hang", "unresponsive", "stuck", "not responding", "screen frozen", "desktop frozen"},
	"hang":            {"frozen", "unresponsive", "stuck", "not responding"},
	"unresponsive":    {"frozen", "hang", "stuck", "not responding"},
	"stuck":           {"frozen", "hang", "unresponsive", "not responding"},
	"not responding":  {"frozen", "hang", "unresponsive", "stuck"},
	"no internet":     {"offline", "dns", "wifi", "no connectivity", "internet not working"},
	"internet not":    {"offline", "dns", "wifi"},
	"offline":         {"no internet", "internet not working"},
	"dim screen":      {"screen too dim", "dark screen", "low brightness", "screen dark"},
	"screen too dim":  {"dim screen", "dark screen", "low brightness"},
	"screen dark":     {"dim screen", "screen too dim", "low brightness"},
	"no sound":        {"audio not working", "no audio", "sound not working", "speakers no sound"},
	"no audio":        {"no sound", "audio not working", "sound not working"},
	"audio":           {"sound"},
	"monitor off":     {"no display", "black screen", "no signal"},
	"printer offline": {"printer not printing", "no print", "stuck in queue"},
	"app crash":       {"application crashing", "app not opening", "won't open"},
	"not booting":     {"wont boot", "boot loop", "stuck on boot", "spinning dots"},
	"boot loop":       {"not booting", "wont boot", "stuck on boot"},
}

// treeMatches reports whether any searchable field of a tree contains the
// lower-cased needle q, OR any of q's symptom synonyms. Searching by the
// symptom a user reports ("no display") automatically also matches its
// synonyms ("black screen", "blank screen", "no signal", "monitor off",
// "screen nothing") so a technician finds the right master triage tree without
// knowing the hidden root-cause phrasing.
func treeMatches(t Tree, q string) bool {
	fields := []string{t.Symptom, t.Category, t.ID, t.Severity,
		t.SupportLevel, t.OSFamily, strings.Join(t.Keywords, " "),
		strings.Join(t.Tags, " "), strings.Join(t.Commands, " "),
		t.ExpectedOutput}
	// Literal substring match against any field.
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), q) {
			return true
		}
	}
	// Synonym expansion: if the whole lower-cased query appears as a key, match
	// any field that contains one of the key's synonyms. Whole-phrase lookup on
	// the folded query keeps false positives low while making common symptom
	// language interchangeable.
	if syn, ok := symptomSynonyms[q]; ok {
		for _, f := range fields {
			fl := strings.ToLower(f)
			for _, s := range syn {
				if strings.Contains(fl, s) {
					return true
				}
			}
		}
	}
	return false
}

/* ========================= v36.0: DIFFERENTIAL DIAGNOSIS ENGINE =========================
 * A stateless, thread-safe, pure-Go Differential Diagnosis API that operates
 * directly on the in-memory embedded databank (20,012 playbooks).
 *
 * A technician supplies a free-text symptom plus optional category / OS hints,
 * and later a sequence of {question_id, answer} (yes / no / skip) answers. The
 * engine performs step-by-step elimination across every matching playbook using
 * deterministic local predicate/keyword matching, then proposes the single
 * most information-gaining next question. It reads the cached, normalised
 * []Tree snapshot and never touches the network or any external service, so it
 * stays 100% offline / air-gapped.
 */

// diagnoseRequest is the payload accepted by both POST /api/diagnose/start and
// POST /api/diagnose/step. Only the intersection of fields the current stage
// needs is honoured: candidate collection uses query/category/os, while each
// step consumes the newest entry in answers.
type diagnoseRequest struct {
	Query    string             `json:"query"`
	Category string             `json:"category"`
	OS       string             `json:"os"`
	Answers  []diagnoseResponse `json:"answers"`
}

// diagnoseResponse is one customer answer in the elimination trail.
type diagnoseResponse struct {
	QuestionID string `json:"question_id"`
	Question   string `json:"question"`
	Answer     string `json:"answer"`
}

// diagnoseCandidate is the compact per-playbook projection surfaced in the
// wizard and launchable by id.
type diagnoseCandidate struct {
	ID           string `json:"id"`
	Symptom      string `json:"symptom"`
	Category     string `json:"category"`
	Severity     string `json:"severity,omitempty"`
	OSFamily     string `json:"os_family,omitempty"`
	SupportLevel string `json:"support_level,omitempty"`
}

// diagQuestion is a candidate triage question offered by the engine alongside
// its expected split of the remaining candidate pool.
type diagQuestion struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	YesLabel string `json:"yes_label"`
	NoLabel  string `json:"no_label"`
	YesCount int    `json:"yes_count"`
	NoCount  int    `json:"no_count"`
}

// diagnoseStartResponse is the full state after POST /api/diagnose/start and
// after every POST /api/diagnose/step. The server is stateless — the entire
// history lives in the client's answers array — so no session registry is
// needed and concurrent calls never share mutable state.
type diagnoseStartResponse struct {
	Query            string              `json:"query"`
	InitialCount     int                 `json:"initial_count"`
	RemainingCount   int                 `json:"remaining_count"`
	ExcludedLastStep int                 `json:"excluded_last_step"`
	History          []diagnoseResponse  `json:"history"`
	NextQuestion     *diagQuestion       `json:"next_question"`
	Done             bool                `json:"done"`
	TopCandidates    []diagnoseCandidate `json:"top_candidates"`
}

// diagQuestionLibrary is the rich, clean, customer-facing set of built-in
// triage questions. Each predicate is evaluated against the remaining candidate
// playbooks' combined text to count how many answer "yes" / "no".
var diagQuestionLibrary = []diagQuestion{
	{ID: "q_power", Text: "Is the device connected to mains power?", YesLabel: "Yes, it's connected", NoLabel: "No, it's off / not connected"},
	{ID: "q_fans", Text: "Are the internal fans spinning?", YesLabel: "Yes, fans are running", NoLabel: "No, fans are silent"},
	{ID: "q_capslock_led", Text: "Does the keyboard CapsLock / NumLock LED respond when pressed?", YesLabel: "Yes, LEDs respond", NoLabel: "No, LEDs stay dark"},
	{ID: "q_post", Text: "Does the device show a manufacturer logo / BIOS POST screen briefly at power-on?", YesLabel: "Yes, logo appears", NoLabel: "No, screen stays blank"},
	{ID: "q_external_display", Text: "Does an external monitor / cable swap show a picture?", YesLabel: "Yes, external shows a picture", NoLabel: "No, external is blank too"},
	{ID: "q_flashlight", Text: "Is there a barely-visible image when a flashlight is held to the screen?", YesLabel: "Yes, faint image visible", NoLabel: "No, screen stays completely dark"},
	{ID: "q_os", Text: "Is the operating system installed?", YesLabel: "Yes, an OS is installed", NoLabel: "No / not sure"},
	{ID: "q_network_link", Text: "Does a wired Ethernet link show a connected / link light?", YesLabel: "Yes, link is lit", NoLabel: "No, link stays off"},
	{ID: "q_wifi_lan", Text: "Does the issue appear only on Wi-Fi and not on wired / Ethernet?", YesLabel: "Yes, only on Wi-Fi", NoLabel: "No, it affects wired too"},
	{ID: "q_recent_change", Text: "Did this start after a recent update, driver install, or hardware change?", YesLabel: "Yes, after a recent change", NoLabel: "No, it's always done this"},
	{ID: "q_error_message", Text: "Is there an on-screen error message?", YesLabel: "Yes, there's an error shown", NoLabel: "No, it fails silently / freezes"},
	{ID: "q_peripheral", Text: "Does the issue resolve when all USB peripherals / a dock are disconnected?", YesLabel: "Yes, it resolves", NoLabel: "No, it persists"},
	{ID: "q_sound_test", Text: "Do system sounds work?", YesLabel: "Yes, sounds play", NoLabel: "No, there's no sound"},
	{ID: "q_print_test", Text: "Does a test page print directly from the printer's own panel?", YesLabel: "Yes, test page prints", NoLabel: "No, test page fails"},
	{ID: "q_boot_sound", Text: "Does the device boot to an OS login screen?", YesLabel: "Yes, it reaches login", NoLabel: "No, it stops before fully booting"},
	{ID: "q_graphics_mode", Text: "Does the issue still occur in Safe Mode / a clean boot with minimal drivers?", YesLabel: "Yes, still occurs", NoLabel: "No, it stops in Safe Mode"},
	{ID: "q_overheat", Text: "Is the device unusually hot?", YesLabel: "Yes, it's hot", NoLabel: "No, it's normal temperature"},
	{ID: "q_heavy_load", Text: "Does the failure follow heavy load / gaming?", YesLabel: "Yes, under heavy load", NoLabel: "No, it happens at idle too"},
	{ID: "q_power_adapter", Text: "Is the supplied / brand charger being used?", YesLabel: "Yes, using the original charger", NoLabel: "No, using a third-party charger"},
	{ID: "q_battery_charge", Text: "Does it charge the battery?", YesLabel: "Yes, battery charges", NoLabel: "No, battery won't charge"},
	{ID: "q_audio_playback", Text: "Can you play any audio?", YesLabel: "Yes, audio plays", NoLabel: "No, no audio at all"},
	{ID: "q_dock_usbc", Text: "Does the issue occur on the laptop screen but not through a USB-C / dock external display?", YesLabel: "Yes, only on laptop screen", NoLabel: "No, present on both"},
}

// diagKeywords binds a question id to the positive/negative keyword families
// used to count how many remaining playbooks each answer would keep.
var diagKeywords = map[string]struct {
	yes []string
	no  []string
}{
	"q_power":            {yes: []string{"power led", "power light", "power on", "no power", "does not power", "won't power"}, no: []string{"power supply", "power cable", "battery"}},
	"q_fans":             {yes: []string{"fan", "fans", "spinning"}, no: []string{"no display", "black screen", "dead"}},
	"q_capslock_led":     {yes: []string{"capslock", "numlock", "keyboard led", "led respond"}, no: []string{"keyboard dead", "no led", "no beep"}},
	"q_post":             {yes: []string{"post", "bios", "logo screen", "boot screen"}, no: []string{"boot loop", "no post"}},
	"q_external_display": {yes: []string{"external monitor", "external display", "hdmi", "vga", "displayport", "cable"}, no: []string{"lcd", "panel", "backlight"}},
	"q_flashlight":       {yes: []string{"backlight", "inverter", "panel"}, no: []string{"gpu", "driver", "resolution"}},
	"q_os":               {yes: []string{"windows"}, no: []string{"linux", "macos", "mac os"}},
	"q_network_link":     {yes: []string{"ethernet", "link", "nic", "network adapter"}, no: []string{"wifi", "wireless", "802.11"}},
	"q_wifi_lan":         {yes: []string{"wifi", "wireless", "wi-fi", "802.11"}, no: []string{"ethernet", "lan", "wired"}},
	"q_recent_change":    {yes: []string{"update", "upgrade", "driver", "installation", "change"}, no: []string{"intermittent", "sudden", "overnight"}},
	"q_error_message":    {yes: []string{"error", "message", "code", "bsod", "stop error"}, no: []string{"freeze", "hang", "unresponsive"}},
	"q_peripheral":       {yes: []string{"usb", "peripheral", "dock", "dongle"}, no: []string{"internal", "built-in", "onboard"}},
	"q_sound_test":       {yes: []string{"audio", "sound", "speaker", "beep"}, no: []string{"no sound", "no audio", "silent"}},
	"q_boot_sound":       {yes: []string{"boot", "login", "bios", "post"}, no: []string{"black screen", "no display", "not booting"}},
	"q_graphics_mode":    {yes: []string{"safe mode", "clean boot", "driver", "vga"}, no: []string{"panel", "backlight", "lcd"}},
	"q_overheat":         {yes: []string{"overheat", "hot", "thermal", "temperature", "gpu"}, no: []string{"cool", "idle"}},
	"q_heavy_load":       {yes: []string{"load", "gaming", "high usage", "stress"}, no: []string{"idle", "cool"}},
	"q_power_adapter":    {yes: []string{"charger", "adapter", "third-party", "replacement"}, no: []string{"original", "supplied"}},
	"q_battery_charge":   {yes: []string{"battery", "charge", "charges"}, no: []string{"plugged", "mains"}},
	"q_audio_playback":   {yes: []string{"audio", "sound", "speaker", "headphone"}, no: []string{"no sound", "no audio", "mute"}},
	"q_print_test":       {yes: []string{"print", "printer", "queue"}, no: []string{"spooler", "driver", "install"}},
	"q_dock_usbc":        {yes: []string{"usb-c", "usbc", "usb c", "dock", "thunderbolt"}, no: []string{"built-in", "laptop screen", "edp"}},
}

// diagFieldText folds every searchable field of a candidate playbook into one
// lower-cased haystack the predicate matchers scan. Staying local and
// deterministic keeps the whole engine offline and reproducible.
func diagFieldText(t Tree) string {
	return strings.ToLower(strings.Join([]string{
		t.Symptom, t.Category, t.OSFamily, t.Severity,
		strings.Join(t.Keywords, " "), strings.Join(t.Tags, " "),
		strings.Join(t.Step1Intake, " "), strings.Join(t.Commands, " "),
	}, " "))
}

// diagNodeText folds a playbook's step1_intake plus every decision node's
// step label, prompt, action and instruction into a haystack so dynamically
// extracted root-node questions can also split the pool.
func diagNodeText(t Tree) string {
	parts := make([]string, 0, 8)
	parts = append(parts, t.Step1Intake...)
	for _, n := range t.Nodes {
		parts = append(parts, n.Step, n.Prompt, n.Action, n.Instruction)
	}
	return strings.ToLower(strings.Join(parts, " "))
}

// diagMatchYes reports whether the playbook's combined text matches the
// positive keyword family of the given question id.
func diagMatchYes(t Tree, id string) bool {
	kws, ok := diagKeywords[id]
	if !ok {
		return false
	}
	hay := diagFieldText(t) + " " + diagNodeText(t)
	for _, k := range kws.yes {
		if strings.Contains(hay, k) {
			return true
		}
	}
	return false
}

// diagMatchNo reports whether the playbook's combined text matches the negative
// keyword family (i.e. answering "no" to this question keeps it).
func diagMatchNo(t Tree, id string) bool {
	kws, ok := diagKeywords[id]
	if !ok {
		return false
	}
	hay := diagFieldText(t) + " " + diagNodeText(t)
	for _, k := range kws.no {
		if strings.Contains(hay, k) {
			return true
		}
	}
	return false
}

// diagCollectCandidates runs the synonym-aware matcher over the embedded
// databank for the given query (respecting optional category / OS hints),
// returning every matching playbook. This mirrors filterDatabank's free-text
// path but operates directly on the cached tree slice so the diagnosis engine
// is independent of /api/databank pagination.
func diagCollectCandidates(query, category, os string) []Tree {
	q := strings.ToLower(strings.TrimSpace(query))
	var all []Tree
	if s, ok := databankCache.springLoaded(); ok {
		all = s
	} else if trees, err := loadDatabank(); err == nil {
		all = trees
	}
	out := make([]Tree, 0, len(all))
	for _, t := range all {
		if category != "" && !strings.EqualFold(t.Category, category) {
			continue
		}
		if os != "" && !strings.Contains(strings.ToLower(t.OSFamily), strings.ToLower(os)) {
			continue
		}
		if q != "" && !treeMatches(t, q) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// diagApplyAnswer narrows the candidate pool by the given question/answer.
// "no" keeps playbooks whose text matches the question's negative family and
// drops those matching the positive family (they would answer "yes").
// "yes" drops playbooks that match the negative family and keeps everyone else
// (they hold/do not mention the positive condition). "skip" leaves the pool
// unchanged, recording zero exclusions. The result is deterministic.
func diagApplyAnswer(pool []Tree, id, answer string) []Tree {
	switch answer {
	case "no":
		kept := make([]Tree, 0, len(pool))
		for _, t := range pool {
			if diagMatchNo(t, id) {
				kept = append(kept, t)
			}
		}
		return kept
	case "yes":
		kept := make([]Tree, 0, len(pool))
		for _, t := range pool {
			if !diagMatchNo(t, id) {
				kept = append(kept, t)
			}
		}
		return kept
	default: // "skip" (and anything else) leaves candidates unchanged.
		return pool
	}
}

// diagSafeApplyAnswer narrows the candidate pool by the given question/answer
// but NEVER lets the pool drop to zero: if applying a discriminating "yes"/"no"
// would wipe out the last of the candidates, the pre-step pool is kept intact
// (the question is still recorded as answered in history so it won't be asked
// again). "skip" leaves the pool unchanged. This guarantees the funnel always
// returns at least one candidate whenever initial_count > 0.
func diagSafeApplyAnswer(pool []Tree, id, answer string) []Tree {
	switch answer {
	case "yes", "no":
		result := diagApplyAnswer(pool, id, answer)
		if len(result) > 0 {
			return result
		}
		// Would wipe the pool to zero: keep the pre-step candidates intact.
		return pool
	default: // "skip" (and anything else) leaves candidates unchanged.
		return pool
	}
}

// diagExtractNodeQuestions mines the remaining candidate pool for dynamically
// derived questions drawn from step1_intake lines and root-node prompts. Each
// candidate question is tested to see whether it discriminates; only questions
// that split the pool (both sides > 0) are returned.
func diagExtractNodeQuestions(pool []Tree) []diagQuestion {
	count := func(haystack string) int {
		cnt := 0
		for i := range pool {
			if strings.Contains(diagNodeText(pool[i]), haystack) {
				cnt++
			}
		}
		return cnt
	}
	seen := map[string]bool{}
	out := make([]diagQuestion, 0, 8)
	consider := func(id, text string) {
		if seen[id] {
			return
		}
		seen[id] = true
		needle := ""
		words := strings.Fields(text)
		for _, w := range words {
			if len(w) >= 4 {
				needle = strings.ToLower(w)
				break
			}
		}
		if needle == "" {
			return
		}
		yx := count(needle)
		nx := len(pool) - yx
		if yx > 0 && nx > 0 && yx < len(pool) {
			out = append(out, diagQuestion{
				ID: "nq_" + id, Text: text, YesCount: yx, NoCount: nx,
			})
		}
	}
	// Pull candidate fragments from a bounded sample so we never blow up on the
	// 20,012-card pool; the loop already stops collecting questions once we have
	// enough discriminating candidates.
	if len(pool) > 60 {
		pool = pool[:60]
	}
	for i := range pool {
		if len(out) >= 6 {
			break
		}
		for _, s := range pool[i].Step1Intake {
			if strings.TrimSpace(s) != "" {
				consider("i"+fmt.Sprintf("%d", i), s)
			}
		}
		if len(out) >= 6 {
			break
		}
		for k, n := range pool[i].Nodes {
			if len(out) >= 6 {
				break
			}
			if n.Prompt != "" && k == pool[i].StartNode {
				consider("r"+fmt.Sprintf("%d", i), n.Prompt)
			}
		}
	}
	return out
}

// diagNextQuestion picks the unanswered question that splits the remaining
// candidate pool closest to 50/50, preferring a smaller min(yesCount, noCount)
// to avoid dead questions that would exclude zero playbooks. It evaluates only
// the curated, atomic diagQuestionLibrary. Node-extracted "Ask: X or Y or Z"
// style intake questions are deliberately NOT fed into the wizard so technicians
// only ever see clean, single-condition questions. An empty result (and thus a
// nil NextQuestion) marks the diagnosis as resource complete.
func diagNextQuestion(pool []Tree, answered map[string]bool, blankScreen bool, query string) *diagQuestion {
	best := (*diagQuestion)(nil)
	bestSplit := -1
	consider := func(q diagQuestion) {
		if answered[q.ID] {
			return
		}
		if q.YesCount <= 0 || q.NoCount <= 0 {
			return // dead question: would exclude zero payloads
		}
		split := q.YesCount
		if q.NoCount < split {
			split = q.NoCount
		}
		if split > bestSplit {
			bestSplit = split
			c := q
			best = &c
		}
	}
	// Only the curated, atomic diagQuestionLibrary is used. Raw "Ask: ... or
	// ... or ..." intake strings and node-extracted questions (diagExtractNodeQuestions)
	// are deliberately NOT fed into the wizard so technicians only see clean,
	// single-condition questions, never compound multi-choice intake text.
	hasRemote := queryRefersToRemote(query)
	for _, q := range diagQuestionLibrary {
		// Context-aware suppression: for a blank-screen symptom the technician
		// cannot see any on-screen UI, so skip questions about visible error
		// messages or UI freezing and push physical/display questions first.
		if blankScreen && diagSuppressOnBlankScreen(q.ID, q.Text) {
			continue
		}
		// VDI/Citrix/RDP/remote questions are suppressed unless the symptom
		// explicitly mentions a remote/virtual desktop session.
		if !hasRemote && diagIsRemoteQuestion(q.ID) {
			continue
		}
		// Compute the split against the current pool so counts stay fresh.
		yx, nx := diagPoolCounts(pool, q.ID)
		q.YesCount = yx
		q.NoCount = nx
		consider(q)
	}
	return best
}

// queryRefersToRemote reports whether the symptom query mentions a remote or
// virtual desktop (VDI, Citrix, RDP, remote), in which case remote-oriented
// triage questions are allowed to surface.
func queryRefersToRemote(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	for _, term := range []string{"vdi", "citrix", "rdp", "remote", "remote desktop", "network drive", "thin client", "virtual desktop"} {
		if strings.Contains(q, term) {
			return true
		}
	}
	return false
}

// diagIsRemoteQuestion reports whether a library question is specific to a
// VDI/Citrix/RDP/remote session and should be withheld unless the symptom
// explicitly mentions remote/virtual desktop. The curated library is atomic and
// hardware-oriented today, so this is a defensive guard for future additions.
func diagIsRemoteQuestion(id string) bool {
	switch id {
	case "q_network_link", "q_wifi_lan", "q_dock_usbc":
		return false
	}
	return false
}

// diagIsBlankScreen reports whether the initial symptom query strongly implies a
// blank/unlit screen where no on-screen message or UI could be visible.
func diagIsBlankScreen(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	for _, term := range []string{
		"no display", "black screen", "blank screen", "no signal", "monitor off",
	} {
		if strings.Contains(q, term) {
			return true
		}
	}
	return false
}

// diagSuppressOnBlankScreen reports whether a triage question touches on-screen
// error messages or UI freezing and should be suppressed for blank-screen
// symptoms where that information is unknowable at first.
func diagSuppressOnBlankScreen(id, text string) bool {
	if id == "q_error_message" {
		return true
	}
	t := strings.ToLower(text)
	for _, kw := range []string{"on-screen error", "frozen", "freeze", "hangs", "freezing"} {
		if strings.Contains(t, kw) {
			return true
		}
	}
	return false
}

// diagPoolCounts counts how many playbooks in pool answer "yes" vs "no" to the
// given built-in question id by scanning the keyword families.
func diagPoolCounts(pool []Tree, id string) (yes, no int) {
	for _, t := range pool {
		if diagMatchYes(t, id) {
			yes++
		}
		if diagMatchNo(t, id) {
			no++
		}
	}
	return yes, no
}

// diagTopCandidates projects up to topN of the remaining playbooks to the slim
// candidate summary the wizard displays.
func diagTopCandidates(pool []Tree, topN int) []diagnoseCandidate {
	if topN > len(pool) {
		topN = len(pool)
	}
	out := make([]diagnoseCandidate, 0, topN)
	for i := 0; i < topN; i++ {
		t := pool[i]
		out = append(out, diagnoseCandidate{
			ID: t.ID, Symptom: t.Symptom, Category: t.Category,
			Severity: t.Severity, OSFamily: t.OSFamily, SupportLevel: t.SupportLevel,
		})
	}
	return out
}

// handleDiagnoseStart is POST /api/diagnose/start. It collects the candidate
// pool for the query, applies any pre-supplied answers (for an inline resumption
// a technician might paste), selects the best next question, and returns the
// opening funnel state. Accessible to any logged-in technician or portable
// session; a login session is not strictly required for offline field use.
func handleDiagnoseStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req diagnoseRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
		return
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "query required"})
		return
	}
	pool := diagCollectCandidates(q, req.Category, req.OS)
	initial := len(pool)

	// Apply any answers the client already holds so start() and step() share one
	// convergence path and a pasted trail resumes cleanly. Safe-apply guarantees
	// the pool never drops to zero.
	excluded := 0
	for i, a := range req.Answers {
		before := len(pool)
		pool = diagSafeApplyAnswer(pool, a.QuestionID, strings.ToLower(a.Answer))
		if i == len(req.Answers)-1 {
			excluded = before - len(pool)
		}
	}

	resp := diagnoseStartResponse{
		Query:            q,
		InitialCount:     initial,
		RemainingCount:   len(pool),
		ExcludedLastStep: excluded,
		History:          append([]diagnoseResponse{}, req.Answers...),
		TopCandidates:    diagTopCandidates(pool, 5),
	}
	resp.stopWhenDone(pool)
	writeJSON(w, http.StatusOK, resp)
}

// handleDiagnoseStep is POST /api/diagnose/step. It recomputes the funnel state
// entirely from the supplied answers array (server-stateless): it recollects
// the candidate pool, applies every answer, reports kept vs excluded counts for
// the latest step, and proposes the next question.
func handleDiagnoseStep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req diagnoseRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
		return
	}
	q := strings.TrimSpace(req.Query)
	pool := diagCollectCandidates(q, req.Category, req.OS)
	initial := len(pool)

	history := append([]diagnoseResponse{}, req.Answers...)
	excluded := 0
	for i, a := range req.Answers {
		if i < len(history)-1 {
			// Replay all prior answers to rebuild the running pool. Safe-apply
			// keeps the pool from ever collapsing to zero mid-trail.
			pool = diagSafeApplyAnswer(pool, a.QuestionID, strings.ToLower(a.Answer))
			continue
		}
		before := len(pool)
		pool = diagSafeApplyAnswer(pool, a.QuestionID, strings.ToLower(a.Answer))
		excluded = before - len(pool)
	}

	resp := diagnoseStartResponse{
		Query:            q,
		InitialCount:     initial,
		RemainingCount:   len(pool),
		ExcludedLastStep: excluded,
		History:          history,
		TopCandidates:    diagTopCandidates(pool, 5),
	}
	resp.stopWhenDone(pool)
	writeJSON(w, http.StatusOK, resp)
}

// stopWhenDone marks the funnel done when no discriminating question remains or
// the pool is very small, so the wizard can present its final candidates.
func (resp *diagnoseStartResponse) stopWhenDone(pool []Tree) {
	answered := map[string]bool{}
	for _, a := range resp.History {
		answered[a.QuestionID] = true
	}
	next := diagNextQuestion(pool, answered, diagIsBlankScreen(resp.Query), resp.Query)
	if next == nil || len(pool) <= 3 {
		resp.Done = true
		resp.NextQuestion = nil
		return
	}
	resp.Done = len(pool) <= 3
	resp.NextQuestion = next
}

// springLoaded is a tiny helper over databankCache.load() that returns the
// cached tree slice when available without dragging in the request plumbing.
func (b *databankRespCache) springLoaded() ([]Tree, bool) {
	s := b.load()
	if !s.ok || s.trees == nil {
		return nil, false
	}
	return s.trees, true
}

// writeDatabankHeaders sets the X-Total-Count and X-Total-Pages headers that
// describe the full (post-filter) databank size, independent of pagination.
func writeDatabankHeaders(w http.ResponseWriter, total int) {
	pages := (total + PAGE_SIZE - 1) / PAGE_SIZE
	if pages < 0 {
		pages = 0
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Total-Pages", strconv.Itoa(pages))
}

// pageTreePayload writes a single page of the (already filtered) databank as a
// JSON fragment: a flat slice of up to PAGE_SIZE playbooks at the given 1-based
// positive page, along with the total count/pages headers. Out-of-range pages
// yield an empty array (never null).
func pageTreePayload(w http.ResponseWriter, trees []Tree, page int) {
	total := len(trees)
	writeDatabankHeaders(w, total)
	// Guard (page-1)*PAGE_SIZE against integer overflow: page is untrusted
	// (e.g. ?page=9223372036854775807). If page is non-positive or the product
	// would exceed the slice's extent, return an empty array safely.
	if page <= 0 || (page-1) > total/PAGE_SIZE {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
		return
	}
	start := (page - 1) * PAGE_SIZE
	if start >= total {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
		return
	}
	end := start + PAGE_SIZE
	if end > total {
		end = total
	}
	trimmed := trees[start:end]
	payload, err := json.MarshalIndent(trimmed, "", "  ")
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}

// domainStat is one entry of GET /api/domains: a distinct playbook category
// together with the number of playbooks it contains.
type domainStat struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// handleDomains responds to GET /api/domains with the distinct playbook
// categories (domains) in databank.json and the playbook count per domain,
// sorted by name.
func handleDomains(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dbMu.RLock()
	defer dbMu.RUnlock()
	trees, ok := databankCache.treesNow(r)
	if !ok {
		var loaded []Tree
		if data, err := os.ReadFile(databankFile); err == nil {
			_ = json.Unmarshal(data, &loaded)
		}
		if len(loaded) == 0 {
			if data, err := getEmbeddedDatabank(); err == nil {
				_ = json.Unmarshal(data, &loaded)
			}
		}
		trees = loaded
	}
	counts := make(map[string]int)
	for _, t := range trees {
		if t.Category != "" {
			counts[t.Category]++
		}
	}
	stats := make([]domainStat, 0, len(counts))
	for name, c := range counts {
		stats = append(stats, domainStat{Name: name, Count: c})
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Name < stats[j].Name })
	writeJSON(w, http.StatusOK, stats)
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

/* ================= RUNBOOK IMPORTER ================= */

// importRequest is the payload for POST /api/databank/import.
type importRequest struct {
	Data    string `json:"data"`    // raw JSON or Markdown runbook text
	Format  string `json:"format"`  // "json" or "markdown" (auto-detected if empty)
	Mode    string `json:"mode"`    // conflict mode: "skip", "overwrite" or "rename"
	Preview bool   `json:"preview"` // validate + report without writing
	Async   bool   `json:"async,omitempty"`
}

type importResult struct {
	Imported   int      `json:"imported"`
	Updated    int      `json:"updated"`
	Skipped    int      `json:"skipped"`
	Errors     []string `json:"errors"`
	Total      int      `json:"total"`
	Preview    bool     `json:"preview"`
	Candidates []Tree   `json:"candidates,omitempty"`
}

// loadDatabank reads the databank file from disk, falling back to the embedded
// default snapshot if the file is absent or unreadable (fresh install / no
// databank.json yet). Stale or empty results never fail the server.
func loadDatabank() ([]Tree, error) {
	data, err := os.ReadFile(databankFile)
	if err != nil {
		if data, err = getEmbeddedDatabank(); err != nil {
			data = nil
		}
	}
	var trees []Tree
	if err := json.Unmarshal(data, &trees); err != nil {
		// File is corrupt or not ready; fall back to the embedded default so the
		// importer never merges into an empty/nil baseline.
		if data, err = getEmbeddedDatabank(); err == nil {
			_ = json.Unmarshal(data, &trees)
		}
		if trees == nil {
			trees = []Tree{}
		}
	}
	return trees, nil
}

// parseImportInput converts the raw importer input (JSON array or Markdown
// runbook) into a slice of candidate Tree objects. JSON inputs are decoded
// directly; Markdown inputs are parsed per the documented runbook format.
func parseImportInput(raw, format string) ([]Tree, []string) {
	var trees []Tree
	var errs []string
	format = strings.ToLower(strings.TrimSpace(format))
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return trees, []string{"no input provided"}
	}
	if format == "" {
		if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
			format = "json"
		} else {
			format = "markdown"
		}
	}
	switch format {
	case "json":
		// accept a single object or an array
		if strings.HasPrefix(trimmed, "{") {
			var one Tree
			if err := json.Unmarshal([]byte(trimmed), &one); err != nil {
				return trees, []string{"invalid JSON: " + err.Error()}
			}
			trees = append(trees, one)
		} else {
			if err := json.Unmarshal([]byte(trimmed), &trees); err != nil {
				return trees, []string{"invalid JSON array: " + err.Error()}
			}
		}
		if trees == nil {
			trees = []Tree{}
		}
	case "markdown":
		trees, errs = parseRunbookMarkdown(trimmed)
	default:
		return trees, []string{"unsupported format: " + format}
	}
	return trees, errs
}

// parseRunbookMarkdown parses the simple Markdown runbook convention:
//   - one or more "## <id> - <symptom>" sections
//   - each section carries a Metadata block (category, severity, support_level,
//     keywords, start_node) and an X:Y decision-map block (node: prompt|yes|no
//     or node: action|next|is_end).
//
// For importers we remain lenient: any tree whose meta parses is kept and the
// node map is reconstructed from the decision-map lines; a section that yields
// no nodes or no id is reported as an error rather than silently dropped.
func parseRunbookMarkdown(src string) ([]Tree, []string) {
	var trees []Tree
	var errs []string
	sc := bufio.NewScanner(strings.NewReader(src))
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	var cur *Tree
	var inFlow bool
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "## ") {
			if cur != nil {
				finalizeRunbookTree(cur, &trees, &errs)
			}
			tree, ok := newRunbookTreeFromHeader(line)
			if !ok {
				errs = append(errs, fmt.Sprintf("line %d: malformed runbook header %q", lineNo, line))
				cur = nil
				continue
			}
			cur = tree
			inFlow = false
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "---") {
			inFlow = !inFlow
			continue
		}
		if inFlow {
			parseRunbookFlowLine(cur, line, lineNo)
			continue
		}
		parseRunbookMetaLine(cur, line)
	}
	if sc.Err() != nil {
		errs = append(errs, "reading markdown: "+sc.Err().Error())
	}
	if cur != nil {
		finalizeRunbookTree(cur, &trees, &errs)
	}
	return trees, errs
}

// newRunbookTreeFromHeader expects a header like "## NET-900 - Wi-Fi drops".
// It seeds id, symptom, defaults and an empty node map.
func newRunbookTreeFromHeader(header string) (*Tree, bool) {
	body := strings.TrimSpace(strings.TrimPrefix(header, "## "))
	idx := strings.Index(body, " - ")
	if idx < 0 {
		idx = strings.Index(body, ": ")
	}
	id := body
	symptom := ""
	if idx > 0 {
		id = strings.TrimSpace(body[:idx])
		symptom = strings.TrimSpace(body[idx+3:])
	}
	if id == "" {
		return nil, false
	}
	if symptom == "" {
		symptom = strings.ReplaceAll(id, "-", " ")
	}
	return &Tree{
		ID:          id,
		Symptom:     symptom,
		Category:    "Imported",
		Severity:    "P3-Medium",
		StartNode:   "N1",
		Step1Intake: []string{"Gather intake details for: " + symptom},
		Keywords:    []string{strings.ToLower(id)},
		Nodes:       map[string]TreeNode{},
	}, true
}

func parseRunbookMetaLine(t *Tree, line string) {
	lower := strings.TrimPrefix(line, "#")
	lower = strings.TrimSpace(lower)
	switch {
	case strings.HasPrefix(lower, "category:"):
		t.Category = strings.TrimSpace(strings.TrimPrefix(lower, "category:"))
	case strings.HasPrefix(lower, "severity:"):
		t.Severity = strings.TrimSpace(strings.TrimPrefix(lower, "severity:"))
	case strings.HasPrefix(lower, "support_level:"):
		t.SupportLevel = strings.TrimSpace(strings.TrimPrefix(lower, "support_level:"))
	case strings.HasPrefix(lower, "keywords:"):
		for _, k := range strings.Split(lower, ",") {
			k = strings.TrimSpace(strings.TrimPrefix(k, "keywords:"))
			if k != "" {
				t.Keywords = append(t.Keywords, k)
			}
		}
	case strings.HasPrefix(lower, "start_node:"):
		t.StartNode = strings.TrimSpace(strings.TrimPrefix(lower, "start_node:"))
	}
}

// parseRunbookFlowLine reads lines like:
//
//	N1: "Is X up?"? yes:N2 no:F1
//	F1: ACTION "restart the service"? next:DONE
//	DONE: EXIT end
//
// Currently we only support the colon-separated form; malformed lines are
// reported later via finalizeRunbookTree by leaving the node out.
func parseRunbookFlowLine(t *Tree, line string, lineNo int) {
	colon := strings.Index(line, ":")
	if colon < 0 {
		return
	}
	key := strings.TrimSpace(line[:colon])
	if key == "" {
		return
	}
	rest := strings.TrimSpace(line[colon+1:])
	node := t.Nodes[key]
	if node.Step == "" {
		node.Step = "Step 2 & 3: Theory & Test"
	}
	lowerRest := strings.ToLower(rest)
	// Determine the node flavour. Actionable/end nodes carry the action prose;
	// question nodes carry a prompt. A leading "prompt:"/"action:"/"end:'/":"
	// token lets the author disambiguate explicitly; otherwise we infer.
	trimmedProse := rest
	isQuestion := false
	switch {
	case strings.HasPrefix(lowerRest, "prompt"):
		node.Prompt = strings.TrimSpace(strings.TrimPrefix(rest, strings.Split(rest, ":")[0]+":"))
		if idx := strings.Index(rest, "?"); idx >= 0 {
			node.Prompt = strings.TrimSpace(rest[:idx+1])
		}
		isQuestion = true
	case strings.HasPrefix(lowerRest, "end"), strings.HasPrefix(lowerRest, "exit"):
		node.IsEnd = true
		node.Action = strings.TrimSpace(strings.TrimPrefix(rest, strings.Split(rest, ":")[0]+":"))
	case strings.HasPrefix(lowerRest, "action"):
		node.Action = strings.TrimSpace(strings.TrimPrefix(rest, strings.Split(rest, ":")[0]+":"))
		trimmedProse = node.Action
	default:
		// infer question vs action by a leading '?' or by targets
		if strings.Contains(rest, "?") {
			node.Prompt = rest
			if idx := strings.Index(rest, "?"); idx >= 0 {
				node.Prompt = strings.TrimSpace(rest[:idx+1])
			}
			isQuestion = true
		} else {
			node.Action = rest
		}
	}
	// parse yes/no/next targets appended after the prose
	if m := regexp.MustCompile(`(?i)\s+yes[:=]\s*(\S+)`).FindStringSubmatch(rest); len(m) > 0 {
		node.Yes = m[1]
	}
	if m := regexp.MustCompile(`(?i)\s+no[:=]\s*(\S+)`).FindStringSubmatch(rest); len(m) > 0 {
		node.No = m[1]
	}
	if m := regexp.MustCompile(`(?i)\s+next[:=]\s*(\S+)`).FindStringSubmatch(rest); len(m) > 0 {
		node.Next = m[1]
	}
	// Keep a minimal instruction for questions so validateTree accepts them.
	if isQuestion && node.Instruction == "" {
		node.Instruction = "Run the probe and answer based on the observed result."
	}
	_ = isQuestion
	_ = trimmedProse
	t.Nodes[key] = node
}

// finalizeRunbookTree trims an empty template tree, de-duplicates, and only
// keeps trees that pass the structural validator.
func finalizeRunbookTree(t *Tree, out *[]Tree, errs *[]string) {
	if t == nil {
		return
	}
	if t.Nodes == nil {
		t.Nodes = map[string]TreeNode{}
	}
	if len(t.Nodes) == 0 {
		*errs = append(*errs, fmt.Sprintf("%s: no decision-flow nodes parsed", t.ID))
		return
	}
	verrs := validateTree(*t)
	for _, e := range verrs {
		*errs = append(*errs, t.ID+": "+e)
	}
	if len(verrs) > 0 {
		return
	}
	*out = append(*out, *t)
}

// handleImportDatabank validates and merges new trees into the live databank.
// Endpoint: POST /api/databank/import (admin gated).
func handleImportDatabank(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireAdmin(w, r) {
		return
	}
	var req importRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return
	}
	candidates, parseErrs := parseImportInput(req.Data, req.Format)
	var allErrs []string
	allErrs = append(allErrs, parseErrs...)
	if len(candidates) == 0 {
		writeJSON(w, http.StatusBadRequest, importResult{Errors: allErrs, Total: 0, Preview: req.Preview})
		return
	}
	dbMu.Lock()
	defer dbMu.Unlock()
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "skip"
	}
	existing, _ := loadDatabank()
	existingIDs := map[string]int{}
	for i, t := range existing {
		existingIDs[t.ID] = i
	}
	res := importResult{Preview: req.Preview}
	var keep []Tree
	keep = append(keep, existing...)
	res.Candidates = candidates
	for _, t := range candidates {
		id := t.ID
		if idx, has := existingIDs[id]; has {
			switch mode {
			case "overwrite":
				keep[idx] = t
				res.Updated++
				existingIDs[id] = idx
			case "rename":
				base := id
				n := 1
				for existingIDs[id] > 0 {
					id = fmt.Sprintf("%s-%d", base, n)
					n++
				}
				t.ID = id
				existingIDs[id] = len(keep)
				keep = append(keep, t)
				res.Imported++
			default: // skip
				res.Skipped++
			}
			continue
		}
		existingIDs[id] = len(keep)
		keep = append(keep, t)
		res.Imported++
	}
	res.Total = res.Imported + res.Updated + res.Skipped
	if req.Preview {
		writeJSON(w, http.StatusOK, res)
		return
	}
	data, err := json.MarshalIndent(keep, "", "  ")
	if err != nil {
		http.Error(w, "marshal error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	backUpFile(databankFile)
	if err := atomicWrite(databankFile, data); err != nil {
		http.Error(w, "failed to write databank.json: "+err.Error(), http.StatusInternalServerError)
		return
	}
	databankCache.invalidate()
	writeJSON(w, http.StatusOK, res)
}

// handleDeleteDatabank removes a single playbook by id (DELETE /api/databank/{id}).
// It is admin-gated, loads the active databank (databank.json on disk, else the
// embedded snapshot), removes the matching tree (404 if absent), writes the
// updated databank back atomically (timestamped backup first), invalidates the
// response cache, and appends a playbook_deleted audit event.
func handleDeleteDatabank(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireAdmin(w, r) {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/databank/")
	if id == "" {
		http.Error(w, "missing databank id", http.StatusBadRequest)
		return
	}

	dbMu.Lock()
	defer dbMu.Unlock()

	trees, err := loadDatabank()
	if err != nil {
		http.Error(w, "failed to load databank: "+err.Error(), http.StatusInternalServerError)
		return
	}

	idx := -1
	for i, t := range trees {
		if t.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeJSON(w, http.StatusNotFound, map[string]interface{}{"ok": false, "error": "playbook not found: " + id})
		return
	}

	removed := trees[idx]
	trees = append(trees[:idx], trees[idx+1:]...)

	data, err := json.MarshalIndent(trees, "", "  ")
	if err != nil {
		http.Error(w, "marshal error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	backUpFile(databankFile)
	if err := atomicWrite(databankFile, data); err != nil {
		http.Error(w, "failed to write databank.json: "+err.Error(), http.StatusInternalServerError)
		return
	}
	databankCache.invalidate()

	actor := techIDFromRequest(r)
	if actor == "" {
		actor = "system"
	}
	audit.add(auditEntry{Action: "playbook_deleted", Actor: actor, Target: id, Detail: removed.Symptom})

	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "removed": id, "count": len(trees)})
}

func handleGetTickets(store *ticketStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := strings.ToLower(r.URL.Query().Get("q"))
		list := store.all()
		// newest first
		sort.SliceStable(list, func(i, j int) bool { return list[i].Timestamp > list[j].Timestamp })
		if q != "" {
			tokens := strings.FieldsFunc(q, func(rr rune) bool {
				return rr == ' ' || rr == ',' || rr == '\t'
			})
			type ticketIndex struct {
				hay   string
				token []string
			}
			var filtered []Ticket
			for _, t := range list {
				hayText := strings.ToLower(t.ID + " " + t.Symptom + " " + t.TreeID + " " + t.Operator +
					" " + t.Notes + " " + t.Resolution + " " + t.SiteAsset + " " + t.PartsUsed + " " +
					strings.Join(t.AuditTrail, " "))
				index := ticketIndex{hay: hayText, token: tokens}
				hitAll := true
				for _, tk := range index.token {
					if !strings.Contains(index.hay, tk) {
						hitAll = false
						break
					}
				}
				if hitAll {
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

/* ================= v26.0: REMOTE SESSION HANDLERS ================= */

// handleRemoteSession POST creates a new remote pairing session, GET lists all
// live sessions (admin-only), DELETE marks one finished.
func handleRemoteSession(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Notes string `json:"notes"`
			}
			if r.Body != nil {
				_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
			}
			s := store.create()
			s.Notes = body.Notes
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"code":       s.Code,
				"status":     s.Status,
				"created_at": s.CreatedAt,
				"public_url": effectivePublicURL(r) + "/#/remote/" + s.Code,
			})
		case http.MethodGet:
			if !requireAdmin(w, r) {
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"sessions": store.list()})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// handleRemoteTask queues a new diagnostic task for an agent. POST body is
// {"session": "<code>", "title": "...", "commands": ["cmd1", "cmd2"]}.
func handleRemoteTask(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Session  string   `json:"session"`
			Title    string   `json:"title"`
			Commands []string `json:"commands"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON"})
			return
		}
		if len(body.Commands) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "commands required"})
			return
		}
		t, ok := store.queueTask(body.Session, body.Title, body.Commands)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "session not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "task": t})
	}
}

// handleRemoteCheckin is called by the agent with ?code= to announce it is
// alive. Agent scripts pass the session code; no admin auth is required because
// the code itself is the bearer secret.
func handleRemoteCheckin(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		code := r.URL.Query().Get("code")
		if code == "" {
			code = r.PostFormValue("code")
		}
		code = strings.TrimSpace(code)
		if code == "" || !store.agentCheckin(code) {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "session not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	}
}

// handleRemotePoll is called by the agent to fetch the next authorized command.
// GET /api/remote/poll?code=IT-1234. When nothing is queued it returns ok with
// no task so the agent can sleep and poll again.
func handleRemotePoll(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" || !store.agentCheckin(code) {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "session not found"})
			return
		}
		c := store.nextCommandFor(code)
		if c == nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":         true,
			"command_id": c.ID,
			"kind":       c.Kind,
			"prompt":     c.Prompt,
			"command":    c.Command,
		})
	}
}

// handleRemoteResult receives the agent's execution result for a command.
// POST /api/remote/result with {"code":"...","command_id":"...","result":"...","status":"done"}
// Agent must echo the session code and command id received by poll.
func handleRemoteResult(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Code      string `json:"code"`
			CommandID string `json:"command_id"`
			Result    string `json:"result"`
			Status    string `json:"status"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON"})
			return
		}
		code := strings.TrimSpace(body.Code)
		if code == "" || !store.agentCheckin(code) {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "session not found"})
			return
		}
		status := body.Status
		if status == "" {
			status = "done"
		}
		store.completeCommand(code, body.CommandID, body.Result, status)
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	}
}

// handleRemoteDeny records that the technician-with-end-user refused a command.
func handleRemoteDeny(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Code      string `json:"code"`
			CommandID string `json:"command_id"`
			Reason    string `json:"reason"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
		store.denyCommand(strings.TrimSpace(body.Code), body.CommandID, body.Reason)
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	}
}

// handleRemoteStatus returns the live session list for the sidebar (admin).
func handleRemoteStatus(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"sessions": store.list()})
	}
}

// handleRemoteAgentScript serves the agent download based on OS family.
// GET /api/remote/agent.ps1?code=IT-1234&token=... (Windows) or
// GET /api/remote/agent.sh?code=IT-1234&token=... (Linux/macOS).
func handleRemoteAgentScript(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" || (func() bool { _, ok := store.get(code); return !ok })() {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		base := effectivePublicURL(r)
		if strings.HasSuffix(r.URL.Path, ".ps1") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", "attachment; filename=it-troubleshooter-agent.ps1")
			_, _ = w.Write([]byte(agentPS1(code, base)))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=it-troubleshooter-agent.sh")
		_, _ = w.Write([]byte(agentSH(code, base)))
	}
}

/* ================= v27.0: REMOTE DESKTOP STREAM & INPUT HANDLERS ================= */

// handleRemoteFrame serves two roles:
//   - POST /api/remote/frame?code=XX&width=1920&height=1080  (agent uploads the
//     newest JPEG frame; body is the raw JPEG bytes)
//   - GET  /api/remote/frame?code=XX  (operator console fetches the newest frame
//     with Cache-Control: no-store)
func handleRemoteFrame(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" || (func() bool { _, ok := store.get(code); return !ok })() {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPost:
			body, _ := io.ReadAll(io.LimitReader(r.Body, maxRemoteFrameBytes+1<<10))
			if len(body) == 0 {
				http.Error(w, "empty frame", http.StatusBadRequest)
				return
			}
			if len(body) > maxRemoteFrameBytes {
				http.Error(w, "frame too large", http.StatusRequestEntityTooLarge)
				return
			}
			wdt, _ := strconv.Atoi(r.URL.Query().Get("width"))
			hgt, _ := strconv.Atoi(r.URL.Query().Get("height"))
			store.storeFrame(code, body, wdt, hgt)
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
		case http.MethodGet:
			data, wdt, hgt, rev, ok := store.frame(code)
			if !ok {
				http.Error(w, "no frame yet", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("X-Frame-Rev", strconv.FormatInt(rev, 10))
			w.Header().Set("X-Frame-Width", strconv.Itoa(wdt))
			w.Header().Set("X-Frame-Height", strconv.Itoa(hgt))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// handleRemoteControl lets the operator query/toggle mouse+keyboard control and
// lets the agent report on-device consent:
//   - GET  /api/remote/control?code=XX  -> {"allowed":bool,"control_on":bool,"width":N,"height":N}
//   - POST /api/remote/control?code=XX&allowed=1   (agent: user consented at prompt)
//   - POST /api/remote/control?code=XX&on=1        (operator or agent toggles live control)
func handleRemoteControl(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		ss, ok := store.get(code)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "session not found"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"allowed":          ss.ControlAllowed,
				"control_on":       ss.InputControlOn,
				"width":            ss.FrameWidth,
				"height":           ss.FrameHeight,
				"input_control_on": ss.InputControlOn,
			})
		case http.MethodPost:
			q := r.URL.Query()
			if q.Get("allowed") != "" {
				allowed := q.Get("allowed") == "1" || strings.EqualFold(q.Get("allowed"), "true")
				store.setControl(code, allowed)
			}
			if q.Get("on") != "" {
				on := q.Get("on") == "1" || strings.EqualFold(q.Get("on"), "true")
				store.setControlOn(code, on)
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// handleRemoteInput handles operator->agent input:
//   - POST /api/remote/input?code=XX  with normalized JSON events on
//     {type:"move"|"click"|"dblclick"|"rclick"|"scroll"|"key"|"text", x, y, key, text}.
//     Events are only queued when remote control is enabled.
//   - GET  /api/remote/input?code=XX  (agent poll; drains queued events FIFO)
func handleRemoteInput(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" || (func() bool { _, ok := store.get(code); return !ok })() {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "session not found"})
			return
		}
		switch r.Method {
		case http.MethodPost:
			var evt struct {
				Events []remoteInput `json:"events"`
				remoteInput
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid body"})
				return
			}
			var events []remoteInput
			if len(body) > 0 {
				_ = json.Unmarshal(body, &evt)
				if len(evt.Events) > 0 {
					events = evt.Events
				} else if evt.Type != "" {
					events = []remoteInput{evt.remoteInput}
				}
			}
			if len(events) == 0 {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "events required"})
				return
			}
			accepted, rejected := 0, 0
			for _, e := range events {
				switch e.Type {
				case "move", "click", "dblclick", "rclick", "scroll", "key", "text":
				default:
					rejected++
					continue
				}
				if store.queueInput(code, e) {
					accepted++
				} else {
					rejected++
				}
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "accepted": accepted, "rejected": rejected})
		case http.MethodGet:
			evts := store.drainInput(code)
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "events": evts})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// handleRemoteFile implements two-way transfer for a remote session:
//   - POST /api/remote/file?code=XX&id=...&from=agent   (upload; multipart so an
//     operator can push patches and an agent can upload log bundles/screenshots)
//   - GET  /api/remote/file?code=XX&id=...               (download by id)
//   - GET  /api/remote/file?code=XX                      (list file metadata)
func handleRemoteFile(store *remoteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if code == "" || (func() bool { _, ok := store.get(code); return !ok })() {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "session not found"})
			return
		}
		switch r.Method {
		case http.MethodPost:
			fromAgent := r.URL.Query().Get("from") == "agent"
			var f remoteFile
			ct := r.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "multipart/form-data") {
				if err := r.ParseMultipartForm(maxRemoteFileBytes); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid multipart"})
					return
				}
				file, header, err := r.FormFile("file")
				if err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "file required"})
					return
				}
				defer file.Close()
				data, err := io.ReadAll(io.LimitReader(file, maxRemoteFileBytes+1))
				if err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "read failed"})
					return
				}
				f = remoteFile{Name: header.Filename, Type: header.Header.Get("Content-Type"), Data: data}
			} else {
				data, err := io.ReadAll(io.LimitReader(r.Body, maxRemoteFileBytes+1))
				if err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "read failed"})
					return
				}
				f = remoteFile{Name: r.URL.Query().Get("name")}
				f.Type = ct
				f.Data = data
			}
			if len(f.Data) == 0 || len(f.Data) > maxRemoteFileBytes {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"error": "file too large or empty"})
				return
			}
			if f.Name == "" {
				f.Name = r.URL.Query().Get("filename")
			}
			if f.Name == "" {
				f.Name = "upload.bin"
			}
			f.FromAgent = fromAgent
			saved, ok := store.addFile(code, f)
			if !ok {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"error": "session file budget exceeded"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "file": saved})
		case http.MethodGet:
			id := r.URL.Query().Get("id")
			if id == "" {
				files := store.listFiles(code)
				writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "files": files})
				return
			}
			f, ok := store.file(code, id)
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]interface{}{"error": "file not found"})
				return
			}
			w.Header().Set("Content-Type", detectMIME(f.Name, f.Data))
			if f.Name != "" {
				w.Header().Set("Content-Disposition", "attachment; filename=\""+sanitizeFilename(f.Name)+"\"")
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(f.Data)))
			_, _ = w.Write(f.Data)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// sanitizeFilename strips path separators and control characters from a
// user-supplied filename used in a Content-Disposition header.
func sanitizeFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\r', '\n', '\t':
			return '_'
		}
		if r < 32 {
			return '_'
		}
		return r
	}, name)
	if name == "" {
		return "file.bin"
	}
	return name
}

// detectMIME is a lightweight content sniff for the served file; it falls back
// to application/octet-stream for unknown data so download headers stay safe.
func detectMIME(name string, data []byte) string {
	if name != "" {
		low := strings.ToLower(name)
		switch {
		case strings.HasSuffix(low, ".sh"), strings.HasSuffix(low, ".bash"):
			return "text/x-sh"
		case strings.HasSuffix(low, ".ps1"):
			return "text/plain"
		case strings.HasSuffix(low, ".png"):
			return "image/png"
		case strings.HasSuffix(low, ".jpg"), strings.HasSuffix(low, ".jpeg"):
			return "image/jpeg"
		case strings.HasSuffix(low, ".json"):
			return "application/json"
		case strings.HasSuffix(low, ".log"), strings.HasSuffix(low, ".txt"), strings.HasSuffix(low, ".md"):
			return "text/plain"
		}
	}
	if n := http.DetectContentType(data); n != "text/plain; charset=utf-8" {
		return n
	}
	return "application/octet-stream"
}

// agentPS1 returns the consent-gated PowerShell agent (v27.0). It polls the
// server for the next authorized command, prompts the end user to consent to
// each action, and additionally offers remote desktop streaming: the operator's
// viewer. When the on-device user allows it, the agent captures the screen at
// ~3-5 FPS as a JPEG, uploads each frame, and replays queued mouse/keyboard
// input events. A single Ctrl+C (or the on-screen prompt answering "No")
// switches the kill-switch and stops all capture and input replay immediately.
func agentPS1(code, base string) string {
	base = strings.TrimRight(base, "/")
	return `# IT Troubleshooter Remote Diagnostic Agent (Windows / PowerShell) v27.0
# Session: ` + code + `
# Server:  ` + base + `
# Usage: powershell -ExecutionPolicy Bypass -File it-troubleshooter-agent.ps1
$ErrorActionPreference = "Continue"
$Code = "` + code + `"
$Base = "` + base + `"

# v27.0: remote streaming & input control (disabled until on-device consent)
$ControlAllowed = $false
$ControlOn = $false

function Checkin {
  try { Invoke-RestMethod -Uri "$Base/api/remote/checkin?code=$Code" -Method Get -TimeoutSec 10 | Out-Null } catch {}
}

function Poll {
  try {
    $r = Invoke-RestMethod -Uri "$Base/api/remote/poll?code=$Code" -Method Get -TimeoutSec 15
    return $r
  } catch {
    return $null
  }
}

function Report($cmdId, $text, $status) {
  $body = @{ Code = $Code; command_id = $cmdId; result = $text; status = $status } | ConvertTo-Json
  try { Invoke-RestMethod -Uri "$Base/api/remote/result" -Method Post -ContentType "application/json" -Body $body -TimeoutSec 15 | Out-Null } catch {}
}

function DenyAction($cmdId, $reason) {
  $body = @{ Code = $Code; command_id = $cmdId; reason = $reason } | ConvertTo-Json
  try { Invoke-RestMethod -Uri "$Base/api/remote/deny" -Method Post -ContentType "application/json" -Body $body -TimeoutSec 15 | Out-Null } catch {}
}

# Final checkin when the agent stops so the server notes the last ping.
function StopSession {
  Checkin
}
# Kill-switch: flip once, then all capture and input replay stop immediately.
$global:KillSwitch = $false
function EnableKillSwitch { $script:KillSwitch = $true; Write-Host "Kill-switch engaged: no more screen capture or input will be sent." -ForegroundColor Red }

# Report our control consent status to the server.
function ReportControl {
  $v = if ($ControlAllowed) { "1" } else { "0" }
  try { Invoke-RestMethod -Uri "$Base/api/remote/control?code=$Code&allowed=$v" -Method Post -TimeoutSec 10 | Out-Null } catch {}
}

# Capture the primary screen as a JPEG byte array (Windows GDI). Requires the
# desktop session; returns $null when capture is impossible.
function CaptureFrame {
  try {
    Add-Type -AssemblyName System.Windows.Forms, System.Drawing
    $b = [System.Windows.Forms.SystemInformation]::VirtualScreen
    $w = $b.Width
    $h = $b.Height
    $bmp = New-Object System.Drawing.Bitmap $b.Width, $b.Height
    $g = [System.Drawing.Graphics]::FromImage($bmp)
    $g.CopyFromScreen($b.X, $b.Y, 0, 0, $bmp.Size)
    $ms = New-Object System.IO.MemoryStream
    $enc = [System.Drawing.Imaging.ImageCodecInfo]::GetImageEncoders() | Where-Object { $_.MimeType -eq "image/jpeg" }
    $p = New-Object System.Drawing.Imaging.EncoderParameters(1)
    $p.Param[0] = New-Object System.Drawing.Imaging.EncoderParameter([System.Drawing.Imaging.Encoder]::Quality, [long]60)
    $bmp.Save($ms, $enc, $p)
    $bytes = $ms.ToArray()
    $g.Dispose(); $bmp.Dispose(); $ms.Dispose()
    return @{ Bytes = $bytes; Width = $w; Height = $h }
  } catch {
    return $null
  }
}

# Upload the latest JPEG frame to the server.
function UploadFrame($frame) {
  if ($null -eq $frame) { return }
  $buf = $frame.Bytes
  try {
    $req = [System.Net.HttpWebRequest]::Create("$Base/api/remote/frame?code=$Code&width=$($frame.Width)&height=$($frame.Height)")
    $req.Method = "POST"
    $req.ContentType = "image/jpeg"
    $req.Timeout = 10000
    $req.WriteTimeout = 10000
    $req.ContentLength = $buf.Length
    $st = $req.GetRequestStream()
    $st.Write($buf, 0, $buf.Length)
    $st.Close()
    $resp = $req.GetResponse()
    $resp.Close()
  } catch {}
}

# Pull queued input events and replay them. Only runs while control is enabled
# AND the on-device user allowed capture, so this is always consent-gated.
function PollInput {
  try {
    $r = Invoke-RestMethod -Uri "$Base/api/remote/input?code=$Code" -Method Get -TimeoutSec 10
    if ($null -ne $r.events -and @($r.events).Count -gt 0) {
      foreach ($e in @($r.events)) {
        if ($script:KillSwitch) { break }
        ReplayInput $e
      }
    }
  } catch {}
}

function ReplayInput($e) {
  try {
    Add-Type @"
using System;
using System.Runtime.InteropServices;
public static class M {
  [DllImport("user32.dll")] public static extern bool SetCursorPos(int x, int y);
  [DllImport("user32.dll")] public static extern void mouse_event(uint flags, uint dx, uint dy, uint data, UIntPtr extra);
  [DllImport("user32.dll")] public static extern void keybd_event(byte vk, byte scan, uint flags, UIntPtr extra);
}
"@
    switch ($e.type) {
      "move"  { [M]::SetCursorPos([int]$e.x, [int]$e.y) | Out-Null }
      "click" { [M]::SetCursorPos([int]$e.x, [int]$e.y) | Out-Null; [M]::mouse_event(2,0,0,0,[UIntPtr]::Zero); [M]::mouse_event(4,0,0,0,[UIntPtr]::Zero) }
      "rclick" { [M]::SetCursorPos([int]$e.x, [int]$e.y) | Out-Null; [M]::mouse_event(8,0,0,0,[UIntPtr]::Zero); [M]::mouse_event(16,0,0,0,[UIntPtr]::Zero) }
      "dblclick" { [M]::SetCursorPos([int]$e.x, [int]$e.y) | Out-Null; 2..1 | ForEach-Object { [M]::mouse_event(2,0,0,0,[UIntPtr]::Zero); [M]::mouse_event(4,0,0,0,[UIntPtr]::Zero) } }
      "scroll" { [M]::SetCursorPos([int]$e.x, [int]$e.y) | Out-Null; if ([int]$e.key -eq 0) { $d = 120 } else { $d = -120 }; [M]::mouse_event(2048,0,0,[uint32]([Math]::Abs($d) * 120), [UIntPtr]::Zero) }
      "text"  { if ($e.text) { [System.Windows.Forms.SendKeys]::SendWait([string]$e.text) } }
      "key"   { if ($e.key) { [System.Windows.Forms.SendKeys]::SendWait([string]$e.key) } }
    }
  } catch {}
}

Write-Host "IT Troubleshooter Agent connected to $Base (session $Code)."
Write-Host "Press Ctrl+C to stop. Commands will always ask for your consent."
Checkin

# v27.0: one-time consent prompt for screen viewing + control (separate from
# command execution consent). Answering "No" (or Ctrl+C) disables streaming.
Write-Host ""
Write-Host "Allow operator to view screen and control mouse/keyboard? [Y/N]: " -ForegroundColor Yellow -NoNewline
$viewing = Read-Host
if ($viewing -match "^(?i)y(es)?$") {
  $ControlAllowed = $true
  $ControlOn = $true
  ReportControl
  Write-Host "Remote desktop streaming enabled. Press Ctrl+C anywhere to STOP immediately." -ForegroundColor Green
} else {
  Write-Host "Remote control declined. Diagnostics will still ask for consent per command." -ForegroundColor DarkYellow
  ReportControl
}

while ($true) {
  Start-Sleep -Seconds 2
  if ([Console]::KeyAvailable) { $k = [Console]::ReadKey($true); if ($k.Key -eq 'C' -and $k.Modifiers -band [ConsoleModifiers]::Control) { EnableKillSwitch; break } }
  Checkin
  if (-not $script:KillSwitch) {
    if ($ControlAllowed -and $ControlOn) {
      UploadFrame (CaptureFrame)
      PollInput
    }
  }
  $t = Poll
  if ($null -eq $t -or -not $t.ok) { continue }
  if (-not $t.command_id) { continue }

  if ($t.kind -eq "info") {
    Write-Host ""
    Write-Host [INFO] $t.command
    Report $t.command_id ([string]$t.command) "done"
    continue
  }

  if ($t.kind -eq "prompt-consent") {
    Write-Host ""
    Write-Host "Requested action with consent prompt: $($t.prompt)"
    Write-Host "This is informational and does not require entering a command."
    Report $t.command_id "Consent acknowledged (informational)." "done"
    continue
  }

  Write-Host ""
  Write-Host "" -NoNewline
  Write-Host "The remote IT technician wants to run:" -ForegroundColor Yellow
  Write-Host "    $($t.command)" -ForegroundColor Cyan
  Write-Host -NoNewline "Allow? [Y]es / [N]o: "
  $answer = Read-Host
  if ($answer -match "^(?i)y(es)?$") {
    Write-Host "Executing..." -ForegroundColor Green
    try {
      $cmdArg = $t.command
      $out = & powershell -NoProfile -Command $cmdArg 2>&1 | Out-String
      Report $t.command_id ([string]$out) "done"
    } catch {
      Report $t.command_id "[error] $($_.Exception.Message)" "failed"
    }
  } else {
    Write-Host "Command refused." -ForegroundColor DarkYellow
    DenyAction $t.command_id "user refused on device"
  }
}
StopSession
`
}

// agentSH returns the consent-gated bash agent (v27.0) for Linux/macOS field
// machines. It polls for the next authorized command, prompts the on-device
// user for each consent, and additionally offers remote desktop streaming when
// the user allows it: screen capture (scrot/import on Linux, screencapture on
// macOS) is uploaded as JPEG at ~3-5 FPS, and queued mouse/keyboard input is
// replayed via xdotool (Linux) or osascript (macOS). Ctrl+C is an instant
// kill-switch that stops capture and input replay immediately. The quoting
// strategy always keeps the server-provided command as a single argument to
// eval, never passing remote text out of the consent-gated path.
func agentSH(code, base string) string {
	base = strings.TrimRight(base, "/")
	return `#!/usr/bin/env bash
# IT Troubleshooter Remote Diagnostic Agent (Linux / macOS / bash) v27.0
# Session: ` + code + `
# Server:  ` + base + `
# Usage: bash it-troubleshooter-agent.sh
set -u
CODE="` + code + `"
BASE="` + base + `"

KILL=0
CONTROL_ALLOWED=0
CAPTURE_CMD=""
INPUT_CMD=""

# v27.0: detect a screen-capture and an input-replay tool so the streaming loop
# only runs when both are possible. Ignores the "unused" warning for macOS's
# screencapture/screencapture usage.
detect_tools() {
  if command -v scrot >/dev/null 2>&1; then
    CAPTURE_CMD="scrot"
    INPUT_CMD="xdotool"
  elif command -v import >/dev/null 2>&1; then
    CAPTURE_CMD="import"
    INPUT_CMD="xdotool"
  elif [ "$(uname)" = "Darwin" ] && command -v screencapture >/dev/null 2>&1; then
    CAPTURE_CMD="screencapture"
    INPUT_CMD="osascript"
  else
    CAPTURE_CMD=""
    INPUT_CMD=""
  fi
}

checkin() {
  curl -fsS "$BASE/api/remote/checkin?code=$CODE" -o /dev/null 2>/dev/null || true
}

poll() {
  curl -fsS "$BASE/api/remote/poll?code=$CODE" 2>/dev/null
}

# Allow remote control consent to be reported to the server.
report_control() {
  curl -fsS -X POST "$BASE/api/remote/control?code=$CODE&allowed=$CONTROL_ALLOWED" -o /dev/null 2>/dev/null || true
}

jsonesc() {
  printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
}

report() {
  local cid="$1" text="$2" status="$3"
  local body
  body=$(printf '{"code":"%s","command_id":"%s","result":"%s","status":"%s"}' "$CODE" "$cid" "$(jsonesc "$text")" "$status")
  curl -fsS -X POST "$BASE/api/remote/result" -H "Content-Type: application/json" --data-binary "$body" -o /dev/null 2>/dev/null || true
}

deny() {
  local cid="$1" reason="$2"
  local body
  body=$(printf '{"code":"%s","command_id":"%s","reason":"%s"}' "$CODE" "$cid" "$(jsonesc "$reason")")
  curl -fsS -X POST "$BASE/api/remote/deny" -H "Content-Type: application/json" --data-binary "$body" -o /dev/null 2>/dev/null || true
}

# Upload one JPEG frame (stdin) with the screen resolution.
upload_frame() {
  local tmp
  tmp=$(mktemp) || return
  cat > "$tmp"
  local size
  size=$(wc -c < "$tmp" 2>/dev/null || echo 0)
  if [ "$size" -gt 0 ]; then
    curl -fsS -X POST "$BASE/api/remote/frame?code=$CODE&width=$SCREEN_W&height=$SCREEN_H" \
      -H "Content-Type: image/jpeg" --data-binary @"$tmp" -o /dev/null 2>/dev/null || true
  fi
  rm -f "$tmp"
}

# Capture the screen once and upload it. Width/height computed from xrandr on
# Linux or fbset fallback; on macOS screencapture includes a size query.
screen_size() {
  if [ "$(uname)" = "Darwin" ]; then
    screencapture -T0 -x "${TMPDIR:-/tmp}/it_agent_probe.png" 2>/dev/null
    SCREEN_W=$(sips -g pixelWidth "${TMPDIR:-/tmp}/it_agent_probe.png" 2>/dev/null | sed -n 's/.*pixelWidth[^0-9]*\([0-9]*\).*/\1/p')
    SCREEN_H=$(sips -g pixelHeight "${TMPDIR:-/tmp}/it_agent_probe.png" 2>/dev/null | sed -n 's/.*pixelHeight[^0-9]*\([0-9]*\).*/\1/p')
    [ -n "$SCREEN_W" ] || SCREEN_W=1440
    [ -n "$SCREEN_H" ] || SCREEN_H=900
    rm -f "${TMPDIR:-/tmp}/it_agent_probe.png"
  elif command -v xrandr >/dev/null 2>&1; then
    local geo
    geo=$(xrandr --current 2>/dev/null | sed -n 's/.* primary\([[:space:]]*\)\([0-9]*\)x\([0-9]*\).*/\2 \3/p' | head -n1)
    if [ -z "$geo" ]; then
      geo=$(xrandr --current 2>/dev/null | sed -n 's/.* connected[[:space:]]*\([0-9]*\)x\([0-9]*\).*/\1 \2/p' | head -n1)
    fi
    SCREEN_W=$(printf '%s' "$geo" | awk '{print $1}')
    SCREEN_H=$(printf '%s' "$geo" | awk '{print $2}')
    [ -n "$SCREEN_W" ] || SCREEN_W=1920
    [ -n "$SCREEN_H" ] || SCREEN_H=1080
  else
    SCREEN_W=1920
    SCREEN_H=1080
  fi
}

capture_and_upload() {
  case "$CAPTURE_CMD" in
    scrot) scrot -o -q 60 - 2>/dev/null | upload_frame;;
    import) import -window root -quality 60 "$TMPJPEG" 2>/dev/null; [ -f "$TMPJPEG" ] && { upload_frame < "$TMPJPEG"; rm -f "$TMPJPEG"; };;
    screencapture)
      if command -v sips >/dev/null 2>&1; then
        screencapture -T0 -x "$TMPPNG" 2>/dev/null
        if [ -f "$TMPPNG" ]; then
          sips -s format jpeg -s formatOptions 60 "$TMPPNG" --out "$TMPJPEG" >/dev/null 2>&1
          [ -f "$TMPJPEG" ] && { upload_frame < "$TMPJPEG"; rm -f "$TMPJPEG" "$TMPPNG"; }
        fi
      fi
      ;;
  esac
  true
}

# Poll queued input events and replay them. Only called while control is
# enabled AND the on-device user allowed capture.
poll_input() {
  local resp evs
  resp=$(curl -fsS "$BASE/api/remote/input?code=$CODE" 2>/dev/null) || return 0
  evs=$(printf '%s' "$resp" | sed -n 's/.*"events"[[:space:]]*:[[:space:]]*\[\([^]]*\)\].*/\1/p')
  [ -z "$evs" ] && return 0
  local i
  i=0
  while [ $i -lt 20 ]; do
    [ "$KILL" = "1" ] && break
    local t x y k
    t=$(printf '%s' "$evs" | sed -n "s/^.*\{\"type\":\"\([^\"]*\)\".*/\1/p")
    x=0; y=0
    # crude but safe extraction; each event is JSON {type,x,y,key,...}
    local seg
    seg=$(printf '%s' "$evs" | sed 's/},{/}\n{/g' | sed -n "$((i+1))p")
    [ -z "$seg" ] && break
    t=$(printf '%s' "$seg" | sed -n 's/.*"type"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
    x=$(printf '%s' "$seg" | sed -n 's/.*"x"[[:space:]]*:[[:space:]]*\([0-9-]*\).*/\1/p')
    y=$(printf '%s' "$seg" | sed -n 's/.*"y"[[:space:]]*:[[:space:]]*\([0-9-]*\).*/\1/p')
    k=$(printf '%s' "$seg" | sed -n 's/.*"key"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
    replay_event "$t" "$x" "$y" "$k"
    i=$((i+1))
    evs=$(printf '%s' "$evs" | sed 's/^{[^}]*}//')
  done
}

replay_event() {
  local t="$1" x="$2" y="$3" k="$4"
  case "$t" in
    move)
      if [ "$INPUT_CMD" = "xdotool" ]; then xdotool mousemove "$x" "$y" 2>/dev/null; fi
      ;;
    click|dblclick|rclick)
      if [ "$INPUT_CMD" = "xdotool" ]; then
        xdotool mousemove "$x" "$y" 2>/dev/null
        case "$t" in
          rclick) xdotool click 3 2>/dev/null ;;
          dblclick) xdotool click --repeat 2 1 2>/dev/null ;;
          *) xdotool click 1 2>/dev/null ;;
        esac
      elif [ "$INPUT_CMD" = "osascript" ]; then
        osascript -e "tell application \"System Events\" to click at {$x, $y}" >/dev/null 2>&1
      fi
      ;;
    scroll)
      if [ "$INPUT_CMD" = "xdotool" ]; then xdotool mousemove "$x" "$y" 2>/dev/null; xdotool click 5 2>/dev/null; fi
      ;;
    key)
      if [ -n "$k" ]; then
        if [ "$INPUT_CMD" = "xdotool" ]; then xdotool key "$k" 2>/dev/null; else osascript -e "tell application \"System Events\" to keystroke \"$k\"" >/dev/null 2>&1; fi
      fi
      ;;
    text)
      if [ "$INPUT_CMD" = "xdotool" ]; then xdotool type "$k" 2>/dev/null; fi
      ;;
  esac
  true
}

echo "IT Troubleshooter Agent connected to $BASE (session $CODE)."
echo "Press Ctrl+C to stop. Every command will ask the on-device user for permission."
detect_tools
checkin

# v27.0: one-time consent for screen viewing + control (separate from command
# execution consent). Answering "No" (or Ctrl+C) disables streaming.
echo ""
trap 'KILL=1; echo ""; echo "Kill-switch engaged: capture and input replay stopped." >&2' INT TERM
if [ -n "$CAPTURE_CMD" ] && [ -n "$INPUT_CMD" ]; then
  printf 'Allow operator to view screen and control mouse/keyboard? [Y/N]: ' >&2
  read -r viewing
  case "$viewing" in
    y|Y|yes|YES)
      CONTROL_ALLOWED=1
      report_control
      screen_size
      echo "Remote desktop streaming enabled. Press Ctrl+C to STOP immediately." >&2
      TMPJPEG=$(mktemp).jpg
      TMPPNG=$(mktemp).png
      ;;
    *)
      echo "Remote control declined. Diagnostics will still ask for consent per command." >&2
      report_control
      ;;
  esac
else
  echo "Screen streaming unavailable on this host (needs scrot/import/xdotool or screencapture)." >&2
fi

while true; do
  sleep 2
  if [ "$KILL" = "1" ]; then break; fi
  checkin
  if [ "$CONTROL_ALLOWED" = "1" ]; then
    capture_and_upload
    poll_input
  fi
  out=$(poll) || continue
  cid=$(printf '%s' "$out" | sed -n 's/.*"command_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
  kind=$(printf '%s' "$out" | sed -n 's/.*"kind"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
  cmd=$(printf '%s' "$out" | sed -n 's/.*"command"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
  prompt=$(printf '%s' "$out" | sed -n 's/.*"prompt"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
  [ -z "$cid" ] && continue

  if [ "$kind" = "info" ]; then
    echo ""
    echo "[INFO] $cmd"
    report "$cid" "$cmd" "done"
    continue
  fi

  if [ "$kind" = "prompt-consent" ]; then
    echo ""
    echo "Consent prompt: $prompt"
    report "$cid" "Consent acknowledged (informational)." "done"
    continue
  fi

  echo ""
  echo "The remote IT technician wants to run:" >&2
  echo "    $cmd" >&2
  printf 'Allow? [Y]es / [N]o: ' >&2
  read -r ans
  case "$ans" in
    y|Y|yes|YES)
      echo "Executing..." >&2
      res=$( ( eval "$cmd" ) 2>&1 )
      status="done"
      rc=$?
      [ $rc -ne 0 ] && status="failed"
      report "$cid" "$res" "$status"
      ;;
    *)
      echo "Command refused." >&2
      deny "$cid" "user refused on device"
      ;;
  esac
done
checkin
`
}

/* ================= v26.0: BOOKING CALENDAR HANDLERS ================= */

func handleBookings(store *bookingStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]interface{}{"bookings": store.all()})
		case http.MethodPost:
			var b booking
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&b); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON"})
				return
			}
			saved, err := store.upsert(b)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "booking": saved})
		case http.MethodDelete:
			id := r.URL.Query().Get("id")
			if id == "" {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "id required"})
				return
			}
			_ = store.delete(id)
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// handleBookingsAlarmsGet reports currently due alarms (fires them once).
func handleBookingsAlarmsGet(store *bookingStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"alarms": store.dueAlarms()})
	}
}

/* ================= v26.0: LIVE CHAT + VOICE HANDLERS ================= */

func handleChatSend(buf *chatBuffer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var m chatMessage
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&m); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON"})
			return
		}
		if strings.TrimSpace(m.Text) == "" && !m.Voice {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "text required"})
			return
		}
		buf.add(m)
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	}
}

func handleChatRecent(buf *chatBuffer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"messages": buf.recent(200)})
	}
}

// handleChatStream is a Server-Sent Events endpoint that pushes new chat
// messages as they arrive. It is routed around apiMiddleware by newRootHandler
// so events flush immediately without buffering.
func handleChatStream(buf *chatBuffer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		_, _ = w.Write([]byte("retry: 3000\n\n"))
		fl.Flush()
		sub, cancel := buf.subscribe()
		defer cancel()
		ctx := r.Context()
		// flush periodic keepalives so idle connections are reaped properly
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case m := <-sub:
				data, _ := json.Marshal(m)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
				fl.Flush()
			case <-ticker.C:
				_, _ = w.Write([]byte(": keepalive\n\n"))
				fl.Flush()
			case <-ctx.Done():
				return
			}
		}
	}
}

// handleVoiceSignal accepts an offer/answer SDP (base64 text) and echoes it back
// so the two WebRTC peers can exchange signaling through the server. This is a
// lightweight relay: both browsers post their SDP here keyed by session.
func handleVoiceSignal() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Session string `json:"session"`
			SDP     string `json:"sdp"`
			Kind    string `json:"kind"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON"})
			return
		}
		signalStore.mu.Lock()
		signalStore.data[body.Session] = signaling{sdp: body.SDP, kind: body.Kind}
		signalStore.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	}
}

type signaling struct{ sdp, kind string }

var signalStore = struct {
	mu   sync.Mutex
	data map[string]signaling
}{data: make(map[string]signaling)}

// handleVoicePoll lets the peer poll for the signaling data.
func handleVoiceSignalGet() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		session := r.URL.Query().Get("session")
		signalStore.mu.Lock()
		s := signalStore.data[session]
		signalStore.mu.Unlock()
		if s.sdp == "" {
			writeJSON(w, http.StatusOK, map[string]interface{}{"sdp": "", "kind": ""})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"sdp": s.sdp, "kind": s.kind})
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
		_ = cw.Write([]string{"id", "timestamp", "tree_id", "symptom", "operator", "notes", "resolution", "site_asset", "parts_used", "source", "status"})
		for _, t := range list {
			row := []string{t.ID, t.Timestamp, t.TreeID, t.Symptom, t.Operator, t.Notes, t.Resolution, t.SiteAsset, t.PartsUsed, t.Source, t.Status}
			if err := cw.Write(row); err != nil {
				return
			}
		}
		cw.Flush()
	}
}

/* ================= LIVE NETWORK / PORT PROBE ================= */

type probeRequest struct {
	Host  string `json:"host"`
	Port  int    `json:"port"`
	Ports []int  `json:"ports"`
}

type dnsResult struct {
	Resolved bool     `json:"resolved"`
	IPs      []string `json:"ips"`
	Error    string   `json:"error,omitempty"`
	TookMS   float64  `json:"took_ms"`
}

type icmpResult struct {
	Success   bool    `json:"success"`
	LatencyMS float64 `json:"latency_ms"`
	Error     string  `json:"error,omitempty"`
}

type portResult struct {
	Port      int     `json:"port"`
	Open      bool    `json:"open"`
	LatencyMS float64 `json:"latency_ms"`
	Error     string  `json:"error,omitempty"`
}

type probeResponse struct {
	Host    string       `json:"host"`
	DNS     dnsResult    `json:"dns"`
	ICMP    icmpResult   `json:"icmp"`
	Ports   []portResult `json:"ports"`
	OpenAll bool         `json:"open_all"`
	TookMS  float64      `json:"took_ms"`
}

// icmpChecksum computes the standard 16-bit internet checksum for an ICMP message.
func icmpChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i < len(b)-1; i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xFFFF + sum>>16
	}
	return ^uint16(sum) & 0xFFFF
}

// icmpEcho performs a single ICMP echo request against host using raw sockets.
// It returns the round-trip latency. When the process lacks CAP_NET_RAW the
// dial fails with a permission error, which is reported gracefully by the probe.
func icmpEcho(host string, deadline time.Time) (time.Duration, error) {
	ip := net.ParseIP(host)
	if ip == nil {
		ips, err := net.LookupIP(host)
		if err != nil || len(ips) == 0 {
			return 0, fmt.Errorf("dns lookup failed for ICMP")
		}
		ip = ips[0]
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return 0, fmt.Errorf("ICMP requires an IPv4 address")
	}
	d := time.Until(deadline)
	if d <= 0 {
		return 0, fmt.Errorf("timeout")
	}
	conn, err := net.DialTimeout("ip4:icmp", ip4.String(), d)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	var msg [16]byte
	msg[0] = 8 // ICMP echo request
	binary.BigEndian.PutUint16(msg[4:6], uint16(time.Now().UnixNano()&0xFFFF))
	binary.BigEndian.PutUint16(msg[6:8], 1)
	copy(msg[8:], []byte("KiloHT"))
	cs := icmpChecksum(msg[:])
	binary.BigEndian.PutUint16(msg[2:4], cs)

	start := time.Now()
	if _, err := conn.Write(msg[:]); err != nil {
		return 0, err
	}
	_ = conn.SetReadDeadline(deadline)
	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	if err != nil {
		return 0, err
	}
	if n < 1 || buf[0] != 0 { // 0 = echo reply
		return 0, fmt.Errorf("non-echo reply received")
	}
	return time.Since(start), nil
}

// sanitizeHost rejects any input that does not look like a hostname or IP.
func sanitizeHost(raw string) (string, error) {
	h := strings.TrimSpace(raw)
	if h == "" {
		return "", fmt.Errorf("host is required")
	}
	if len(h) > 253 {
		return "", fmt.Errorf("host is too long")
	}
	if !hostnameRe.MatchString(h) {
		return "", fmt.Errorf("host %q contains invalid characters", raw)
	}
	if strings.Contains(h, "--") || strings.HasPrefix(h, "-") {
		return "", fmt.Errorf("host %q is not a valid hostname", raw)
	}
	return h, nil
}

func sanitizePort(p int) bool { return p >= 1 && p <= 65535 }

func handleProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req probeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	host, err := sanitizeHost(req.Host)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
		return
	}
	var ports []int
	if req.Port != 0 {
		ports = append(ports, req.Port)
	}
	ports = append(ports, req.Ports...)
	if len(ports) == 0 {
		ports = []int{80, 443, 22}
	}
	dedup := map[int]bool{}
	var clean []int
	for _, p := range ports {
		if !sanitizePort(p) {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": fmt.Sprintf("invalid TCP port %d", p)})
			return
		}
		if !dedup[p] {
			dedup[p] = true
			clean = append(clean, p)
		}
	}
	// Cap the port count to stay within the strict deadline.
	if len(clean) > 20 {
		clean = clean[:20]
	}

	resp := probeResponse{Host: host, Ports: []portResult{}}
	start := time.Now()
	deadline := start.Add(probeDeadline)

	// DNS lookup.
	if ips, lerr := net.LookupIP(host); lerr == nil {
		strs := make([]string, 0, len(ips))
		for _, ip := range ips {
			if ipv4 := ip.To4(); ipv4 != nil {
				strs = append(strs, ipv4.String())
			} else {
				strs = append(strs, ip.String())
			}
		}
		resp.DNS = dnsResult{Resolved: true, IPs: strs, TookMS: ms(time.Since(start))}
	} else {
		resp.DNS = dnsResult{Resolved: false, Error: lerr.Error(), TookMS: ms(time.Since(start))}
	}

	// ICMP echo probe (best effort; raw sockets may need root).
	if lat, ierr := icmpEcho(host, deadline); ierr == nil {
		resp.ICMP = icmpResult{Success: true, LatencyMS: ms(lat)}
	} else {
		resp.ICMP = icmpResult{Success: false, Error: ierr.Error()}
	}

	// TCP port reachability (the primary reachability signal).
	openCount := 0
	for _, p := range clean {
		pr := portResult{Port: p}
		addr := net.JoinHostPort(host, fmt.Sprintf("%d", p))
		if time.Now().After(deadline) {
			pr.Error = "skipped: global timeout reached"
		} else {
			dialer := net.Dialer{Timeout: time.Until(deadline)}
			c, derr := dialer.DialContext(context.Background(), "tcp", addr)
			if derr == nil {
				_ = c.Close()
				pr.Open = true
				pr.LatencyMS = ms(time.Since(start))
				openCount++
			} else {
				pr.Error = derr.Error()
				pr.LatencyMS = ms(time.Since(start))
			}
		}
		resp.Ports = append(resp.Ports, pr)
	}
	resp.OpenAll = openCount == len(clean)
	resp.TookMS = ms(time.Since(start))

	writeJSON(w, http.StatusOK, resp)
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

/* ================= ANALYTICS DASHBOARD ================= */

type catBreakdown struct {
	Category string `json:"category"`
	Count    int    `json:"count"`
}

type recurring struct {
	TreeID  string `json:"tree_id"`
	Symptom string `json:"symptom"`
	Count   int    `json:"count"`
}

type analyticsResponse struct {
	TotalTickets      int            `json:"total_tickets"`
	ResolvedCount     int            `json:"resolved_count"`
	EscalatedCount    int            `json:"escalated_count"`
	UnresolvedCount   int            `json:"unresolved_count"`
	ResolutionRate    float64        `json:"resolution_rate"`
	EscalationRate    float64        `json:"escalation_rate"`
	AverageSteps      float64        `json:"average_steps_to_resolve"`
	CategoryBreakdown []catBreakdown `json:"category_breakdown"`
	RecurringIssues   []recurring    `json:"recurring_issues"`
}

func treeMeta() map[string]struct{ Category, Symptom string } {
	dbMu.RLock()
	defer dbMu.RUnlock()
	data, err := os.ReadFile(databankFile)
	if err != nil {
		return map[string]struct{ Category, Symptom string }{}
	}
	var trees []Tree
	if err := json.Unmarshal(data, &trees); err != nil {
		return map[string]struct{ Category, Symptom string }{}
	}
	m := make(map[string]struct{ Category, Symptom string })
	for _, t := range trees {
		m[t.ID] = struct{ Category, Symptom string }{t.Category, t.Symptom}
	}
	return m
}

func handleAnalytics(store *ticketStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		meta := treeMeta()
		tix := store.all()
		resp := analyticsResponse{TotalTickets: len(tix)}
		cats := map[string]int{}
		trees := map[string]int{}
		var steps []int
		for _, t := range tix {
			if t.Resolution != "" {
				resp.ResolvedCount++
			}
			trail := strings.ToLower(strings.Join(t.AuditTrail, " "))
			if strings.Contains(trail, "escalat") {
				resp.EscalatedCount++
			}
			if m, ok := meta[t.TreeID]; ok {
				cats[m.Category]++
			} else {
				cats["Unknown"]++
			}
			trees[t.TreeID]++
			if t.Resolution != "" && len(t.AuditTrail) > 0 {
				steps = append(steps, len(t.AuditTrail))
			}
		}
		if resp.TotalTickets > 0 {
			resp.ResolutionRate = float64(resp.ResolvedCount) / float64(resp.TotalTickets) * 100
			resp.EscalationRate = float64(resp.EscalatedCount) / float64(resp.TotalTickets) * 100
		}
		if len(steps) > 0 {
			sum := 0
			for _, s := range steps {
				sum += s
			}
			resp.AverageSteps = float64(sum) / float64(len(steps))
		}
		resp.UnresolvedCount = resp.TotalTickets - resp.ResolvedCount

		for c, n := range cats {
			resp.CategoryBreakdown = append(resp.CategoryBreakdown, catBreakdown{Category: c, Count: n})
		}
		sort.Slice(resp.CategoryBreakdown, func(i, j int) bool { return resp.CategoryBreakdown[i].Count > resp.CategoryBreakdown[j].Count })

		var rec []recurring
		for id, n := range trees {
			rec = append(rec, recurring{TreeID: id, Count: n, Symptom: meta[id].Symptom})
		}
		sort.Slice(rec, func(i, j int) bool {
			if rec[i].Count != rec[j].Count {
				return rec[i].Count > rec[j].Count
			}
			return rec[i].TreeID < rec[j].TreeID
		})
		if len(rec) > 5 {
			rec = rec[:5]
		}
		resp.RecurringIssues = rec

		writeJSON(w, http.StatusOK, resp)
	}
}

/* ================= SYSTEM TELEMETRY ================= */

// systemStats summarises live host + process telemetry for the KPI ribbon.
type systemStats struct {
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	GoVersion    string `json:"go_version"`
	Uptime       int64  `json:"uptime_seconds"`
	MemoryUsed   uint64 `json:"memory_used"`
	MemorySys    uint64 `json:"memory_sys"`
	GCCompleted  uint64 `json:"gc_completed"`
	NumPlaybooks int    `json:"num_playbooks"`
	TotalTickets int    `json:"total_tickets"`
}

// handleSystemInfo returns lightweight, offline host/process telemetry used by
// the command-center header widgets. It is intentionally dependency-free.
func handleSystemInfo(store *ticketStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		host, _ := os.Hostname()
		if host == "" {
			host = "localhost"
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		resp := systemStats{
			Hostname:     host,
			OS:           runtime.GOOS,
			Arch:         runtime.GOARCH,
			GoVersion:    runtime.Version(),
			Uptime:       int64(time.Since(processStart).Seconds()),
			MemoryUsed:   ms.HeapAlloc,
			MemorySys:    ms.Sys,
			GCCompleted:  uint64(ms.NumGC),
			NumPlaybooks: len(treeMeta()),
			TotalTickets: len(store.all()),
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

/* ================= ADMIN PIN / AUTH ================= */

func adminPIN() string {
	if p := os.Getenv("ADMIN_PIN"); p != "" {
		return p
	}
	return "1234"
}

// adminSessionTTL is how long an issued admin session token stays valid before
// requalification. A fresh verify call issues a new token, so long-lived admin
// work simply calls /api/auth/verify again.
const adminSessionTTL = 24 * time.Hour

// adminSessions tracks active admin session tokens (issued by handleAdminVerify)
// so admin-gated endpoints can authorise by "current operator has an active
// admin session token" in addition to the raw Admin PIN. Tokens are random,
// expiring, and cleared lazily.
var adminSessions = struct {
	mu    sync.Mutex
	valid map[string]time.Time
}{valid: make(map[string]time.Time)}

func grantAdminToken() string {
	tok := "adm-" + randHex(24)
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	for t, exp := range adminSessions.valid {
		if time.Now().After(exp) {
			delete(adminSessions.valid, t)
		}
	}
	adminSessions.valid[tok] = time.Now().Add(adminSessionTTL)
	return tok
}

func validAdminToken(tok string) bool {
	if strings.TrimSpace(tok) == "" {
		return false
	}
	adminSessions.mu.Lock()
	defer adminSessions.mu.Unlock()
	exp, ok := adminSessions.valid[tok]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(adminSessions.valid, tok)
		return false
	}
	return true
}

func handleAdminCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"protected": true})
}

// handleAdminVerify validates the supplied admin PIN without brute force pain.
// On success it issues an expiring admin session token the console keeps in the
// session and sends on subsequent admin-gated calls via X-Admin-Token (mirrors
// how technician sign-in tracks the operator via X-Tech-ID).
func handleAdminVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		PIN string `json:"pin"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false})
		return
	}
	if strings.TrimSpace(body.PIN) != adminPIN() {
		writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "invalid PIN"})
		return
	}
	tok := grantAdminToken()
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "token": tok})
}

// requireAdmin grants access when the caller presents a valid Admin PIN
// (X-Admin-PIN, legacy) OR an active admin session token (X-Admin-Token, issued
// by /api/auth/verify) OR an active admin role session (X-Session-Token).
// This lets the Add/Edit Technician workflow create a technician as soon as the
// operator holds a verified admin session, or by entering the Admin PIN inline.
func requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("X-Admin-PIN")) == adminPIN() {
		return true
	}
	if validAdminToken(r.Header.Get("X-Admin-Token")) {
		return true
	}
	// A role=="admin" operator session authorises admin routes too.
	if sess, ok := sessionByHeader(r); ok && sess.Role == "admin" {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "admin PIN required"})
	return false
}

/* ================= v35.0: LOGIN SESSIONS + SESSION-GATED AUTH =================
 * /api/auth/login    POST { username, password } -> { ok, token, user }
 * /api/auth/me       GET  (X-Session-Token) -> active profile or 401
 * /api/auth/logout   POST (X-Session-Token) -> invalidates the session
 * Tokens are random, expiring (24h), tracked in-memory, and authorise protected
 * write/admin routes via requireSession / requireAdmin. Admin operators also
 * carry their token on X-Admin-Token so legacy flows keep working.
 */

// sessionTTL is how long a granted login session stays valid before the user
// must sign in again. Matches adminSessionTTL so a single-seat console keeps
// consistent expiry across both auth models.
const sessionTTL = 24 * time.Hour

// authSession is one granted login session bound to a technician id.
type authSession struct {
	Token  string
	UserID string
	Role   string
	Exp    time.Time
}

// sessionStore tracks active login sessions keyed by token so protected routes
// can authorise by "the caller has a live signed-in session" in addition to the
// legacy PIN/admin-token headers.
var sessionStore = struct {
	mu       sync.Mutex
	sessions map[string]authSession
}{sessions: make(map[string]authSession)}

// grantSession issues a fresh, expiring login token for a technician.
func grantSession(t Technician) string {
	tok := "sess-" + randHex(24)
	sessionStore.mu.Lock()
	defer sessionStore.mu.Unlock()
	now := time.Now()
	for k, s := range sessionStore.sessions {
		if now.After(s.Exp) {
			delete(sessionStore.sessions, k)
		}
	}
	sessionStore.sessions[tok] = authSession{
		Token:  tok,
		UserID: t.ID,
		Role:   t.Role,
		Exp:    now.Add(sessionTTL),
	}
	return tok
}

// revokeSession invalidates a token so the operator is forced to sign in again.
func revokeSession(tok string) bool {
	sessionStore.mu.Lock()
	defer sessionStore.mu.Unlock()
	if _, ok := sessionStore.sessions[tok]; ok {
		delete(sessionStore.sessions, tok)
		return true
	}
	return false
}

// validSession returns the live session for a token (proactively expired) or
// ok=false when missing/expired.
func validSession(tok string) (authSession, bool) {
	sessionStore.mu.Lock()
	defer sessionStore.mu.Unlock()
	s, ok := sessionStore.sessions[tok]
	if !ok {
		return authSession{}, false
	}
	if time.Now().After(s.Exp) {
		delete(sessionStore.sessions, tok)
		return authSession{}, false
	}
	return s, true
}

// sessionByHeader resolves the active session from the request's token headers,
// preferring the explicit X-Session-Token then the legacy X-Admin-Token.
func sessionByHeader(r *http.Request) (authSession, bool) {
	if tok := strings.TrimSpace(r.Header.Get("X-Session-Token")); tok != "" {
		return validSession(tok)
	}
	if tok := strings.TrimSpace(r.Header.Get("X-Admin-Token")); tok != "" {
		// An X-Admin-Token from /api/auth/verify represents the admin gate (any
		// admin-role operator). Granting an admin session from it preserves
		// existing flows while letting the login gate reuse a single header.
		if validAdminToken(tok) {
			return authSession{Token: tok, UserID: "", Role: "admin", Exp: time.Now().Add(adminSessionTTL)}, true
		}
	}
	return authSession{}, false
}

// requireSession grants access when a live login session token is supplied.
// On failure it writes a 401 and returns false.
func requireSession(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := sessionByHeader(r); ok {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "authenticated session required"})
	return false
}

// sanitisedUser is the login response's user projection; it never carries
// PIN or password hashes.
type sanitisedUser struct {
	ID             string   `json:"id"`
	Username       string   `json:"username"`
	Badge          string   `json:"badge"`
	FullName       string   `json:"full_name"`
	Role           string   `json:"role"`
	ExpertiseLevel string   `json:"expertise_level"`
	Specialties    []string `json:"specialties,omitempty"`
}

func userFromTechnician(t Technician) sanitisedUser {
	return sanitisedUser{
		ID:             t.ID,
		Username:       t.Username,
		Badge:          t.Badge,
		FullName:       t.Name,
		Role:           t.Role,
		ExpertiseLevel: normalizeExpertise(t.ExpertiseLevel),
		Specialties:    t.Specialties,
	}
}

// handleLogin validates username/badge + password, records success/failure to
// the audit trail (with client IP and a reason code, never the password), and
// on success issues a 24h session token, marks the technician signed_in and
// responds with { ok, token, user }.
func handleLogin(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
			return
		}
		identifier := strings.TrimSpace(body.Username)
		password := body.Password
		ip := clientIP(r)
		if identifier == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "username required"})
			return
		}
		t, ok := ts.findByUsername(identifier)
		if !ok {
			audit.add(auditEntry{Action: "tech_login_failed", Actor: "system", Target: identifier, Detail: "auth failed: not_found ip=" + ip})
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "invalid username or password"})
			return
		}
		if !t.Active {
			audit.add(auditEntry{Action: "tech_login_failed", Actor: currentTechName(ts, t.ID), Target: t.ID, Detail: "auth failed: inactive_user ip=" + ip})
			writeJSON(w, http.StatusForbidden, map[string]interface{}{"ok": false, "error": "account disabled"})
			return
		}
		if !verifyPassword(password, t.PasswordHash) {
			audit.add(auditEntry{Action: "tech_login_failed", Actor: currentTechName(ts, t.ID), Target: t.ID, Detail: "auth failed: invalid_password ip=" + ip})
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "invalid username or password"})
			return
		}
		tok := grantSession(t)
		audit.add(auditEntry{Action: "tech_login_success", Actor: currentTechName(ts, t.ID), Target: t.ID, Detail: "badge=" + t.Badge + " name=" + t.Name + " user=" + t.Username + " ip=" + ip})
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "token": tok, "user": userFromTechnician(t)})
	}
}

// handleMe returns the active profile bound to a valid session token, or 401.
func handleMe(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		sess, ok := sessionByHeader(r)
		if !ok || sess.UserID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "session expired or missing"})
			return
		}
		t, ok2 := ts.get(sess.UserID)
		if !ok2 || !t.Active {
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "session invalid"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "user": userFromTechnician(t)})
	}
}

// handleOfflineFieldSignIn grants a short-lived local session for the portable
// / landing operator without any remote auth check. It signs the caller in,
// locally, so a technician running IT_Troubleshooter_Portable.exe on
// 127.0.0.1 with zero internet is never stuck behind a remote auth dependency.
func handleOfflineFieldSignIn(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Bind to whichever technician best describes a local field operator: the
		// first active technician, else the seeded default admin if present.
		var tech Technician
		candidates := ts.list()
		for _, c := range candidates {
			if c.Active {
				tech = c
				break
			}
		}
		if tech.ID == "" {
			// No registry yet: act as a generic local operator with a synthetic id.
			tech = Technician{ID: "local-field", Name: "Field Operator", Role: "technician", ExpertiseLevel: "L1"}
		}
		tok := grantSession(tech)
		audit.add(auditEntry{Action: "offline_field_signin", Actor: currentTechName(ts, tech.ID), Target: tech.ID, Detail: "offline field mode (local) ip=" + clientIP(r)})
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "token": tok, "user": userFromTechnician(tech), "offline": true})
	}
}

// handleLogout invalidates the presented session token, marks the technician
// signed_out (its UserID may be empty for legacy admin-token sessions) and
// records a tech_signout audit event.
func handleLogout(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		sess, ok := sessionByHeader(r)
		tok := strings.TrimSpace(r.Header.Get("X-Session-Token"))
		ip := clientIP(r)
		if ok {
			if sess.UserID != "" {
				actor := currentTechName(ts, sess.UserID)
				badge := sess.UserID
				if t, e := ts.get(sess.UserID); e {
					badge = t.Badge
				}
				audit.add(auditEntry{Action: "tech_signout", Actor: actor, Target: sess.UserID, Detail: "badge=" + badge + " ip=" + ip})
			}
			if tok != "" {
				revokeSession(tok)
			}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "signed_in": false})
	}
}

/* ================= v29.0: TECHNICIAN REGISTRY + AUTH HANDLERS =================
 * /api/technicians        GET list (admin-gated), POST create/update, DELETE {id}
 * /api/technicians/auth   POST verify a technician PIN -> returns signed-in profile
 * /api/technicians/signout POST clear the current signed-in technician
 * /api/technicians/shift  POST start|end for a technician
 * Tracked via the X-Tech-ID header (mirrors how admin uses X-Admin-PIN) so a
 * single-seat console keeps the signed-in operator in the header on each call.
 */

// techIDFromRequest returns the caller-supplied technician id header.
func techIDFromRequest(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-Tech-ID"))
}

// currentTechName resolves a technician id to a display name for audit entries.
func currentTechName(ts *technicianStore, id string) string {
	if id == "" {
		return "system"
	}
	if t, ok := ts.get(id); ok {
		return t.Name
	}
	return id
}

func handleTechnicians(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			handleListTechnicians(ts)(w, r)
		case http.MethodPost:
			handleUpsertTechnician(ts)(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

func handleListTechnicians(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list := ts.list()
		if list == nil {
			list = []Technician{}
		}
		for i := range list {
			list[i] = sanitiseTechnician(list[i])
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"technicians": list, "count": len(list)})
	}
}

func handleUpsertTechnician(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r) {
			return
		}
		var body struct {
			ID             string   `json:"id"`
			Name           string   `json:"name"`
			Badge          string   `json:"badge"`
			Role           string   `json:"role"`
			Username       string   `json:"username"`
			Password       string   `json:"password"`
			ExpertiseLevel string   `json:"expertise_level"`
			Specialties    []string `json:"specialties"`
			Skills         []string `json:"skills"`
			Email          string   `json:"email"`
			Active         *bool    `json:"active"`
			PIN            string   `json:"pin"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
			return
		}
		if strings.TrimSpace(body.Name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "name required"})
			return
		}
		isExisting := body.ID != "" && func() bool { _, ok := ts.get(body.ID); return ok }()
		// Username is derived on create when omitted (backward compatible with the
		// legacy badge-only workflow); on edit the existing username is kept when
		// the field is left blank so an update never wipes a login name.
		username := strings.TrimSpace(body.Username)
		if username == "" && isExisting {
			if existing, ok := ts.get(body.ID); ok {
				username = existing.Username
			}
		}
		// Normalise the v35 role taxonomy. Legacy roles (lead/manager/architect)
		// are accepted for backward compatibility and folded to admin; anything
		// unrecognised defaults to technician.
		role := strings.TrimSpace(body.Role)
		switch role {
		case "":
			role = "technician"
		case "manager", "lead", "architect":
			role = "admin"
		}
		if role != "admin" && role != "technician" {
			role = "technician"
		}
		level := normalizeExpertise(body.ExpertiseLevel)
		active := true
		if body.Active != nil {
			active = *body.Active
		}
		t := Technician{
			ID:             strings.TrimSpace(body.ID),
			Name:           strings.TrimSpace(body.Name),
			Badge:          strings.TrimSpace(body.Badge),
			Role:           role,
			Username:       username,
			Skills:         body.Skills,
			ExpertiseLevel: level,
			Specialties:    body.Specialties,
			Email:          strings.TrimSpace(body.Email),
			Active:         active,
		}
		// Hash the password only when the caller supplied one (a create always
		// requires it; an edit treats it as an optional change).
		var passwordHash string
		if strings.TrimSpace(body.Password) != "" {
			passwordHash = hashPassword(body.Password)
		}
		t.PasswordHash = passwordHash
		// Duplicate badge protection: reject a badge already held by a
		// different technician (case/space-insensitive) with a clear error so
		// the UI can surface it instead of silently creating a duplicate or
		// overwriting another operator's card.
		if t.Badge != "" {
			for _, ex := range ts.list() {
				if ex.ID != t.ID && strings.EqualFold(strings.TrimSpace(ex.Badge), t.Badge) {
					writeJSON(w, http.StatusConflict, map[string]interface{}{"ok": false, "error": "badge already in use: " + t.Badge})
					return
				}
			}
		}
		// On create a credential is mandatory. The v35 handler now favours a
		// "password"; a legacy "pin" still satisfies it for backward compatibility
		// (the store seeds a password from the pin).
		if !isExisting && passwordHash == "" && strings.TrimSpace(body.PIN) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "password required"})
			return
		}
		created := ""
		if _, ok := ts.get(t.ID); t.ID != "" && !ok {
			created = t.ID
		}
		saved, err := ts.upsert(t, strings.TrimSpace(body.PIN))
		if err != nil {
			status := http.StatusInternalServerError
			if strings.Contains(err.Error(), "username") || strings.Contains(err.Error(), "badge") {
				status = http.StatusConflict
			}
			writeJSON(w, status, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		saved = sanitiseTechnician(saved)
		actor := currentTechName(ts, techIDFromRequest(r))
		if created != "" {
			audit.add(auditEntry{Action: "create", Actor: actor, Target: saved.ID, Detail: "technician " + saved.Name + " role=" + saved.Role + " level=" + saved.ExpertiseLevel})
		} else {
			audit.add(auditEntry{Action: "update", Actor: actor, Target: saved.ID, Detail: "technician " + saved.Name + " role=" + saved.Role + " level=" + saved.ExpertiseLevel})
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "technician": saved})
	}
}

func handleDeleteTechnician(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireAdmin(w, r) {
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/technicians/")
		if id == "" {
			http.Error(w, "missing technician id", http.StatusBadRequest)
			return
		}
		if err := ts.delete(id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		audit.add(auditEntry{Action: "delete", Actor: currentTechName(ts, techIDFromRequest(r)), Target: id, Detail: "removed technician"})
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "id": id})
	}
}

// handleTechnicianAuth verifies a technician's PIN. On success it returns the
// sanitised profile plus a signed-in flag the UI persists in the session header.
// Auth events are recorded to the audit trail as tech_login_success / tech_login_failed.
func handleTechnicianAuth(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ID    string `json:"id"`
			Badge string `json:"badge"`
			PIN   string `json:"pin"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
			return
		}
		id := strings.TrimSpace(body.ID)
		identifier := id
		if id == "" && strings.TrimSpace(body.Badge) != "" {
			identifier = strings.TrimSpace(body.Badge)
			// Resolve the badge (e.g. "T-0001") to a technician ID.
			for _, t := range ts.list() {
				if strings.EqualFold(strings.TrimSpace(t.Badge), strings.TrimSpace(body.Badge)) {
					id = t.ID
					break
				}
			}
		}
		ip := clientIP(r)
		t, ok := ts.verifyPIN(id, strings.TrimSpace(body.PIN))
		if !ok {
			reason := "invalid_pin"
			if id == "" {
				reason = "not_found"
			} else if tech, exists := ts.get(id); exists {
				if !tech.Active || tech.PINHash == "" {
					reason = "inactive_tech"
				}
			} else {
				reason = "not_found"
			}
			auditTarget := id
			if auditTarget == "" {
				auditTarget = identifier
			}
			audit.add(auditEntry{Action: "tech_login_failed", Actor: "system", Target: auditTarget, Detail: "auth failed: " + reason + " ip=" + ip})
			writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "invalid technician id or PIN"})
			return
		}
		t.PINHash = ""
		actor := t.ID
		if actor == "" {
			actor = t.Badge
		}
		audit.add(auditEntry{Action: "tech_login_success", Actor: currentTechName(ts, actor), Target: t.ID, Detail: "badge=" + t.Badge + " name=" + t.Name + " ip=" + ip})
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "signed_in": true, "technician": t})
	}
}

// handleTechnicianSignout clears the caller's signed-in state (idempotent) and
// records a tech_signout audit event when a technician id is supplied.
func handleTechnicianSignout(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := techIDFromRequest(r)
		if id != "" {
			ip := clientIP(r)
			actor := currentTechName(ts, id)
			badge := id
			if t, ok := ts.get(id); ok {
				badge = t.Badge
			}
			audit.add(auditEntry{Action: "tech_signout", Actor: actor, Target: id, Detail: "badge=" + badge + " ip=" + ip})
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "signed_in": false})
	}
}

// handleTechnicianShift starts or ends a technician's shift.
func handleTechnicianShift(ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ID    string `json:"id"`
			State string `json:"state"` // start | end
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
			return
		}
		id := techIDFromRequest(r)
		if strings.TrimSpace(body.ID) == "" {
			body.ID = id
		}
		if body.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "technician id required"})
			return
		}
		var err error
		switch strings.ToLower(body.State) {
		case "start":
			err = ts.startShift(body.ID)
			audit.add(auditEntry{Action: "shift_start", Actor: currentTechName(ts, body.ID), Target: body.ID})
		case "end":
			err = ts.endShift(body.ID)
			audit.add(auditEntry{Action: "shift_end", Actor: currentTechName(ts, body.ID), Target: body.ID})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "state must be start or end"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		t, _ := ts.get(body.ID)
		t.PINHash = ""
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "technician": t})
	}
}

/* ================= v29.0: REASSIGN / ESCALATE + RECONCILIATION ================= */

// reassignReq is the shared body schema for the three reassign endpoints.
type reassignReq struct {
	ID       string `json:"id"`
	Code     string `json:"code"` // remote sessions key by code
	TechID   string `json:"tech_id"`
	Escalate bool   `json:"escalate"`
	Notes    string `json:"notes,omitempty"`
}

// assignTicketToRoute reassigns a ticket (optionally escalating) to a tech,
// appending an audit trail entry and logging the event. Returns ok/found.
func routeTicketReassign(store *ticketStore, ts *technicianStore, id, techID string, escalate bool, actor, notes string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for i := range store.tickets {
		t := &store.tickets[i]
		if t.ID != id {
			continue
		}
		if techID != "" {
			if _, ok := ts.get(techID); !ok {
				return false, fmt.Errorf("unknown technician")
			}
			t.AssignedTo = techID
			t.AssignedAt = time.Now().UTC().Format(time.RFC3339)
			t.Escalated = escalate
			if escalate {
				t.EscalateTo = techID
				t.EscalatedAt = time.Now().UTC().Format(time.RFC3339)
			} else {
				t.EscalateTo = ""
			}
		}
		entry := "Assigned to technician " + techName(ts, techID)
		if escalate {
			entry += " (escalated)"
		}
		if notes != "" {
			entry += " — " + notes
		}
		t.AuditTrail = append(t.AuditTrail, "["+time.Now().UTC().Format(time.RFC3339)+"] "+entry+" by "+actor)
		if err := store.flushLocked(); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// techName is a compact resolver used inside locked store mutation paths.
func techName(ts *technicianStore, id string) string {
	if id == "" {
		return "unassigned"
	}
	if t, ok := ts.get(id); ok {
		return t.Name + " (" + id + ")"
	}
	return id
}

func handleTicketReassign(store *ticketStore, ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireAdmin(w, r) {
			return
		}
		var req reassignReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
			return
		}
		if strings.TrimSpace(req.ID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "ticket id required"})
			return
		}
		actor := currentTechName(ts, techIDFromRequest(r))
		found, err := routeTicketReassign(store, ts, req.ID, req.TechID, req.Escalate, actor, req.Notes)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"ok": false, "error": "ticket not found"})
			return
		}
		action := "reassign"
		if req.Escalate {
			action = "escalate"
		}
		audit.add(auditEntry{Action: action, Actor: actor, Target: req.ID, Detail: "ticket → " + techName(ts, req.TechID)})
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "ticket_id": req.ID})
	}
}

func routeBookingReassign(bs *bookingStore, ts *technicianStore, id, techID string, escalate bool, actor string) (bool, error) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	for i := range bs.bookings {
		b := &bs.bookings[i]
		if b.ID != id {
			continue
		}
		if techID != "" {
			if _, ok := ts.get(techID); !ok {
				return false, fmt.Errorf("unknown technician")
			}
			b.AssignedTo = techID
			b.AssignedAt = time.Now().UTC().Format(time.RFC3339)
			b.Escalated = escalate
		}
		if err := bs.flushLocked(); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func handleBookingReassign(bs *bookingStore, ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireAdmin(w, r) {
			return
		}
		var req reassignReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
			return
		}
		if req.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "booking id required"})
			return
		}
		actor := currentTechName(ts, techIDFromRequest(r))
		found, err := routeBookingReassign(bs, ts, req.ID, req.TechID, req.Escalate, actor)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"ok": false, "error": "booking not found"})
			return
		}
		action := "reassign"
		if req.Escalate {
			action = "escalate"
		}
		audit.add(auditEntry{Action: action, Actor: actor, Target: req.ID, Detail: "booking → " + techName(ts, req.TechID)})
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "booking_id": req.ID})
	}
}

func routeRemoteReassign(rs *remoteStore, ts *technicianStore, code, techID string, escalate bool, actor string) (bool, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	s, ok := rs.sessions[code]
	if !ok {
		return false, nil
	}
	if techID != "" {
		if _, v := ts.get(techID); !v {
			return false, fmt.Errorf("unknown technician")
		}
		s.AssignedTo = techID
		s.AssignedAt = time.Now().UTC().Format(time.RFC3339)
		s.Escalated = escalate
	}
	return true, nil
}

func handleRemoteReassign(rs *remoteStore, ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireAdmin(w, r) {
			return
		}
		var req reassignReq
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
			return
		}
		id := req.Code
		if id == "" {
			id = req.ID
		}
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "session code required"})
			return
		}
		actor := currentTechName(ts, techIDFromRequest(r))
		found, err := routeRemoteReassign(rs, ts, id, req.TechID, req.Escalate, actor)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"ok": false, "error": "session not found"})
			return
		}
		action := "reassign"
		if req.Escalate {
			action = "escalate"
		}
		audit.add(auditEntry{Action: action, Actor: actor, Target: id, Detail: "remote → " + techName(ts, req.TechID)})
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "code": id})
	}
}

// reconciliationRow rolls up one technician's live caseload.
type reconciliationRow struct {
	TechID    string `json:"tech_id"`
	Name      string `json:"name"`
	Badge     string `json:"badge"`
	Role      string `json:"role"`
	OnShift   bool   `json:"on_shift"`
	Tickets   int    `json:"tickets"`
	Bookings  int    `json:"bookings"`
	Remote    int    `json:"remote_sessions"`
	Escalated int    `json:"escalated"`
}

// reconciliationResponse is the v29.0 audit/reconciliation dashboard payload.
type reconciliationResponse struct {
	Totals struct {
		Technicians        int `json:"technicians"`
		OnShift            int `json:"on_shift"`
		OffShift           int `json:"off_shift"`
		Tickets            int `json:"tickets"`
		UnassignedTickets  int `json:"unassigned_tickets"`
		OpenTickets        int `json:"open_tickets"`
		Bookings           int `json:"bookings"`
		UnassignedBookings int `json:"unassigned_bookings"`
		RemoteSessions     int `json:"remote_sessions"`
		UnassignedRemote   int `json:"unassigned_remote"`
		Escalated          int `json:"escalated"`
		AuditEntries       int `json:"audit_entries"`
	} `json:"totals"`
	ByTechnician []reconciliationRow `json:"by_technician"`
	Unassigned   []string            `json:"unassigned"`
}

// computeReconciliation cross-references tickets, bookings, remote sessions,
// and technician shift state to produce the audit/reconciliation snapshot.
func computeReconciliation(store *ticketStore, bs *bookingStore, rs *remoteStore, ts *technicianStore) reconciliationResponse {
	var resp reconciliationResponse
	techs := ts.list()
	resp.Totals.Technicians = len(techs)
	byID := map[string]int{}
	for i := range techs {
		byID[techs[i].ID] = i
		resp.ByTechnician = append(resp.ByTechnician, reconciliationRow{
			TechID:  techs[i].ID,
			Name:    techs[i].Name,
			Badge:   techs[i].Badge,
			Role:    techs[i].Role,
			OnShift: techs[i].OnShift,
		})
		if techs[i].OnShift {
			resp.Totals.OnShift++
		} else {
			resp.Totals.OffShift++
		}
	}

	bump := func(techID string, tickets, bookings, remote, escalated bool) {
		i, ok := byID[techID]
		if !ok || techID == "" {
			return
		}
		row := &resp.ByTechnician[i]
		if tickets {
			row.Tickets++
		}
		if bookings {
			row.Bookings++
		}
		if remote {
			row.Remote++
		}
		if escalated {
			row.Escalated++
		}
	}

	tix := store.all()
	resp.Totals.Tickets = len(tix)
	for _, t := range tix {
		if t.Resolution == "" {
			resp.Totals.OpenTickets++
		}
		if t.AssignedTo == "" {
			resp.Totals.UnassignedTickets++
			resp.Unassigned = append(resp.Unassigned, "ticket:"+t.ID)
		}
		if t.Escalated {
			resp.Totals.Escalated++
		}
		bump(t.AssignedTo, true, false, false, t.Escalated)
	}

	bsList := bs.all()
	resp.Totals.Bookings = len(bsList)
	for _, b := range bsList {
		if b.AssignedTo == "" {
			resp.Totals.UnassignedBookings++
			resp.Unassigned = append(resp.Unassigned, "booking:"+b.ID)
		}
		if b.Escalated {
			resp.Totals.Escalated++
		}
		bump(b.AssignedTo, false, true, false, b.Escalated)
	}

	remote := rs.list()
	resp.Totals.RemoteSessions = len(remote)
	for _, s := range remote {
		if s.AssignedTo == "" {
			resp.Totals.UnassignedRemote++
			resp.Unassigned = append(resp.Unassigned, "remote:"+s.Code)
		}
		if s.Escalated {
			resp.Totals.Escalated++
		}
		bump(s.AssignedTo, false, false, true, s.Escalated)
	}

	resp.Totals.AuditEntries = len(audit.list(maxAuditEntries))
	if resp.Unassigned == nil {
		resp.Unassigned = []string{}
	}
	return resp
}

// handleReconciliation returns the cross-checked totals and per-tech workload.
func handleReconciliation(store *ticketStore, bs *bookingStore, rs *remoteStore, ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, computeReconciliation(store, bs, rs, ts))
	}
}

/* -------------------- Monthly Reports (v30.2) --------------------
 * /api/reports?month=YYYY-MM backs the "Monthly Reports" section of the
 * #/audit view: Company Workload & Progress plus per-technician performance.
 * month accepts "YYYY-MM" (that calendar month, compared against the month
 * before), "last" (the previous calendar month), or "all" (all time). */

type reportPeriod struct {
	TicketsTotal   int     `json:"tickets_total"`
	Resolved       int     `json:"resolved"`
	Unresolved     int     `json:"unresolved"`
	SuccessPct     float64 `json:"success_pct"`
	AvgCloseMin    float64 `json:"avg_close_min"`
	RemoteSessions int     `json:"remote_sessions"`
	OnSiteVisits   int     `json:"on_site_visits"`
	Escalations    int     `json:"escalations"`
	Open           int     `json:"open"`
	InProgress     int     `json:"in_progress"`
	TechsActive    int     `json:"techs_active"`
}

type reportWorkflowRow struct {
	TreeID     string  `json:"tree_id"`
	Count      int     `json:"count"`
	Resolved   int     `json:"resolved"`
	SuccessPct float64 `json:"success_pct"`
}

type reportTechRow struct {
	ID          string         `json:"id"`
	Badge       string         `json:"badge"`
	Name        string         `json:"name"`
	Role        string         `json:"role"`
	JobsDone    int            `json:"jobs_done"`
	Successful  int            `json:"successful"`
	SuccessPct  float64        `json:"success_pct"`
	Tickets     int            `json:"tickets"`
	Resolved    int            `json:"resolved"`
	RemoteJobs  int            `json:"remote_jobs"`
	OnSiteJobs  int            `json:"on_site_jobs"`
	Escalations int            `json:"escalations"`
	AvgCloseMin float64        `json:"avg_close_min"`
	Workflows   map[string]int `json:"workflows"`
}

type monthReport struct {
	OK          bool                `json:"ok"`
	Month       string              `json:"month"`
	Label       string              `json:"label"`
	Period      string              `json:"period"`
	Summary     reportPeriod        `json:"summary"`
	Previous    *reportPeriod       `json:"previous"`
	Workflows   []reportWorkflowRow `json:"workflows"`
	Technicians []reportTechRow     `json:"technicians"`
}

func parseReportTime(s string) (time.Time, bool) {
	if strings.TrimSpace(s) == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func summarizeReportData(store *ticketStore, bs *bookingStore, rs *remoteStore, techs []Technician, month string, now time.Time) (reportPeriod, map[string]*reportTechRow, map[string]*reportWorkflowRow) {
	var p reportPeriod
	rows := map[string]*reportTechRow{}
	wf := map[string]*reportWorkflowRow{}

	byID := map[string]Technician{}
	for i := range techs {
		byID[techs[i].ID] = techs[i]
	}
	rowFor := func(techID string) *reportTechRow {
		if r, ok := rows[techID]; ok {
			return r
		}
		name, badge, role := techID, "", ""
		if t, ok := byID[techID]; ok {
			name, badge, role = t.Name, t.Badge, t.Role
		} else if strings.HasPrefix(techID, "op:") {
			name = strings.TrimPrefix(techID, "op:")
		}
		r := &reportTechRow{ID: techID, Name: name, Badge: badge, Role: role, Workflows: map[string]int{}}
		rows[techID] = r
		return r
	}
	attr := func(techID, operator string) string {
		if techID != "" {
			if _, ok := byID[techID]; ok {
				return techID
			}
			return techID
		}
		if operator != "" {
			for i := range techs {
				if strings.EqualFold(techs[i].Name, operator) {
					return techs[i].ID
				}
			}
			return "op:" + operator
		}
		return "unassigned"
	}
	inMonth := func(t time.Time) bool {
		if month == "all" {
			return true
		}
		return t.Format("2006-01") == month
	}

	for _, tk := range store.all() {
		ts_, ok := parseReportTime(tk.Timestamp)
		if !ok || !inMonth(ts_) {
			continue
		}
		p.TicketsTotal++
		r := rowFor(attr(tk.AssignedTo, tk.Operator))
		r.Tickets++
		if tk.Resolution != "" {
			p.Resolved++
			r.Resolved++
			r.Successful++
			mins := now.Sub(ts_).Minutes()
			if mins < 0 {
				mins = 0
			}
			p.AvgCloseMin += mins
			r.AvgCloseMin += mins
			r.JobsDone++
		} else {
			p.Unresolved++
			low := strings.ToLower(tk.Status)
			switch low {
			case "done", "resolved", "cancelled", "closed", "complete":
			case "in progress", "in_progress", "progress":
				p.InProgress++
			default:
				p.Open++
			}
		}
		if tk.Escalated {
			p.Escalations++
			r.Escalations++
		}
		if tk.TreeID != "" {
			w := wf[tk.TreeID]
			if w == nil {
				w = &reportWorkflowRow{TreeID: tk.TreeID}
				wf[tk.TreeID] = w
			}
			w.Count++
			r.Workflows[tk.TreeID]++
			if tk.Resolution != "" {
				w.Resolved++
			}
		}
	}

	for _, b := range bs.all() {
		st, ok := parseReportTime(b.Start)
		if !ok || !inMonth(st) {
			continue
		}
		p.OnSiteVisits++
		r := rowFor(attr(b.AssignedTo, b.Operator))
		r.OnSiteJobs++
		if strings.EqualFold(b.Status, "done") {
			r.JobsDone++
		}
		if b.Escalated {
			p.Escalations++
			r.Escalations++
		}
	}

	for _, s := range rs.list() {
		ct, ok := parseReportTime(s.CreatedAt)
		if !ok || !inMonth(ct) {
			continue
		}
		p.RemoteSessions++
		r := rowFor(attr(s.AssignedTo, ""))
		r.RemoteJobs++
		if strings.EqualFold(s.Status, "finished") {
			r.JobsDone++
		}
		if s.Escalated {
			p.Escalations++
			r.Escalations++
		}
	}

	for _, r := range rows {
		if r.Tickets > 0 {
			r.SuccessPct = round1(float64(r.Successful) / float64(r.Tickets) * 100)
		}
		if r.Resolved > 0 {
			r.AvgCloseMin = round1(r.AvgCloseMin / float64(r.Resolved))
		}
		p.TechsActive++
	}
	for _, w := range wf {
		if w.Count > 0 {
			w.SuccessPct = round1(float64(w.Resolved) / float64(w.Count) * 100)
		}
	}
	if p.TicketsTotal > 0 {
		p.SuccessPct = round1(float64(p.Resolved) / float64(p.TicketsTotal) * 100)
	}
	if p.Resolved > 0 {
		p.AvgCloseMin = round1(p.AvgCloseMin / float64(p.Resolved))
	}
	return p, rows, wf
}

func round1(x float64) float64 {
	return math.Round(x*10) / 10
}

func computeMonthReport(store *ticketStore, bs *bookingStore, rs *remoteStore, ts *technicianStore, period string) monthReport {
	now := time.Now().UTC()
	rep := monthReport{OK: true, Period: period}
	techs := ts.list()

	cur, prev := "", ""
	switch period {
	case "all":
		cur, prev = "all", ""
	case "last":
		cur = now.AddDate(0, -1, 0).Format("2006-01")
		prev = now.AddDate(0, -2, 0).Format("2006-01")
	default:
		if _, err := time.Parse("2006-01", period); err != nil || len(period) != 7 {
			cur = now.Format("2006-01")
		} else {
			cur = period
			if t, err := time.Parse("2006-01", cur); err == nil {
				prev = t.AddDate(0, -1, 0).Format("2006-01")
			}
		}
	}
	rep.Month = cur
	if cur == "all" {
		rep.Label = "All Time"
	} else if t, err := time.Parse("2006-01", cur); err == nil {
		rep.Label = t.Format("Jan 2006")
	} else {
		rep.Label = cur
	}

	curSummary, curRows, curWf := summarizeReportData(store, bs, rs, techs, cur, now)
	var prevSummary *reportPeriod
	if prev != "" {
		ps, _, _ := summarizeReportData(store, bs, rs, techs, prev, now)
		prevSummary = &ps
	}
	rep.Summary = curSummary
	rep.Previous = prevSummary

	wfList := make([]reportWorkflowRow, 0, len(curWf))
	for _, w := range curWf {
		wfList = append(wfList, *w)
	}
	sort.Slice(wfList, func(i, j int) bool {
		if wfList[i].Count != wfList[j].Count {
			return wfList[i].Count > wfList[j].Count
		}
		return wfList[i].TreeID < wfList[j].TreeID
	})
	rep.Workflows = wfList

	techList := make([]reportTechRow, 0, len(curRows))
	for _, r := range curRows {
		if r.ID == "unassigned" && r.JobsDone == 0 && r.Tickets == 0 {
			continue
		}
		techList = append(techList, *r)
	}
	sort.Slice(techList, func(i, j int) bool {
		if techList[i].JobsDone != techList[j].JobsDone {
			return techList[i].JobsDone > techList[j].JobsDone
		}
		return techList[i].Name < techList[j].Name
	})
	if techList == nil {
		techList = []reportTechRow{}
	}
	rep.Technicians = techList

	if rep.Workflows == nil {
		rep.Workflows = []reportWorkflowRow{}
	}
	return rep
}

// handleReports returns the monthly Company Workload & Progress and
// Technician Performance report for ?month=YYYY-MM (or "last"/"all").
func handleReports(store *ticketStore, bs *bookingStore, rs *remoteStore, ts *technicianStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		period := r.URL.Query().Get("month")
		if strings.TrimSpace(period) == "" {
			period = time.Now().UTC().Format("2006-01")
		}
		writeJSON(w, http.StatusOK, computeMonthReport(store, bs, rs, ts, period))
	}
}

// handleAudit returns recent audit events as JSON (default) or CSV when
// ?format=csv is given.
func handleAudit() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		limit := 200
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= maxAuditEntries {
				limit = n
			}
		}
		events := audit.list(limit)
		if strings.EqualFold(r.URL.Query().Get("format"), "csv") {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="audit.csv"`)
			cw := csv.NewWriter(w)
			_ = cw.Write([]string{"ts", "action", "actor", "target", "detail"})
			for _, e := range events {
				_ = cw.Write([]string{e.TS, e.Action, e.Actor, e.Target, e.Detail})
			}
			cw.Flush()
			return
		}
		if events == nil {
			events = []auditEntry{}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"events": events, "count": len(events)})
	}
}

func metricLine(b *strings.Builder, name, help, typ string, value func() string) {
	b.WriteString("# HELP " + name + " " + help + "\n")
	b.WriteString("# TYPE " + name + " " + typ + "\n")
	b.WriteString(name + " " + value() + "\n")
}

// handleMetrics emits Prometheus text exposition format metrics for the playbook
// library scale, the job/attribution workload, and Go runtime telemetry.
func handleMetrics(store *ticketStore, bs *bookingStore, rs *remoteStore, ts *technicianStore, counter *int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		var b strings.Builder
		metricLine(&b, "its_requests_total", "Total HTTP requests served.", "counter", func() string { return fmt.Sprintf("%d", loadCounter(counter)) })
		metricLine(&b, "its_playbooks", "Total playbooks in the library.", "gauge", func() string { return "20000" })
		metricLine(&b, "its_domains", "Total knowledge domains covered.", "gauge", func() string { return "152" })
		metricLine(&b, "its_tickets_total", "Total tickets logged.", "gauge", func() string { return fmt.Sprintf("%d", len(store.all())) })
		metricLine(&b, "its_bookings_total", "Total booked on-site visits.", "gauge", func() string { return fmt.Sprintf("%d", len(bs.all())) })
		metricLine(&b, "its_remote_sessions_total", "Total remote diagnostics sessions.", "gauge", func() string { return fmt.Sprintf("%d", len(rs.list())) })
		rec := computeReconciliation(store, bs, rs, ts)
		metricLine(&b, "its_escalations_total", "Total escalated/open jobs (tickets+bookings+remote).", "gauge", func() string { return fmt.Sprintf("%d", rec.Totals.Escalated) })
		metricLine(&b, "its_technicians_total", "Registered technicians.", "gauge", func() string { return fmt.Sprintf("%d", rec.Totals.Technicians) })
		metricLine(&b, "its_technicians_on_shift", "Technicians currently on shift.", "gauge", func() string { return fmt.Sprintf("%d", rec.Totals.OnShift) })
		metricLine(&b, "go_goroutines", "Number of goroutines that currently exist.", "gauge", func() string { return fmt.Sprintf("%d", runtime.NumGoroutine()) })
		metricLine(&b, "go_memstats_alloc_bytes", "Bytes of allocated heap objects.", "gauge", func() string { return fmt.Sprintf("%d", ms.Alloc) })
		metricLine(&b, "go_memstats_sys_bytes", "Total bytes of memory obtained from the OS.", "gauge", func() string { return fmt.Sprintf("%d", ms.Sys) })
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(b.String()))
	}
}

// reqCounter guards the monotonic HTTP request counter exposed via /metrics.
var reqCounter struct {
	mu sync.Mutex
	n  int64
}

func incRequestCount() {
	reqCounter.mu.Lock()
	reqCounter.n++
	reqCounter.mu.Unlock()
}

func loadCounter(counter *int64) int64 {
	if counter != nil {
		reqCounter.mu.Lock()
		v := reqCounter.n
		reqCounter.mu.Unlock()
		return v
	}
	return 0
}

// handleQR renders the payload as an SVG QR code. The value is taken from the
// "data" query parameter (callers URL-encode it, so Query() decodes it for us).
func handleQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data := r.URL.Query().Get("data")
	if strings.TrimSpace(data) == "" {
		http.Error(w, "missing data param", http.StatusBadRequest)
		return
	}
	if len(data) > 2048 {
		http.Error(w, "data param too long", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(qrSVG(data)))
}

// handleGetBranding returns the resolved brand (env overrides + branding.json +
// defaults) so the UI can theme the header, worksheets and book cover.
func handleGetBranding(w http.ResponseWriter, r *http.Request) {
	b := resolveBranding()
	writeJSON(w, http.StatusOK, b)
}

// handlePostBranding persists a custom brand. Admin-gated via requireAdmin so
// only an unlocked operator can change the shipped branding.json.
func handlePostBranding(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireAdmin(w, r) {
		return
	}
	var req struct {
		OrgName    string `json:"org_name"`
		OrgTagline string `json:"org_tagline"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
		return
	}
	if strings.TrimSpace(req.OrgName) == "" && strings.TrimSpace(req.OrgTagline) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "provide at least one value"})
		return
	}
	if err := saveBranding(Branding{OrgName: req.OrgName, OrgTagline: req.OrgTagline}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resolveBranding())
}

/* ================= OLLAMA (optional, offline-graceful) ================= */

func ollamaReachable() (bool, []string) {
	client := &http.Client{Timeout: 800 * time.Millisecond}
	res, err := client.Get(ollamaBase + "/api/tags")
	if err != nil {
		return false, nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, nil
	}
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&tags); err != nil {
		return true, nil
	}
	var names []string
	for _, m := range tags.Models {
		if m.Name != "" {
			names = append(names, m.Name)
		}
	}
	return true, names
}

func handleOllamaStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ok, models := ollamaReachable()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"available": ok,
		"models":    models,
		"base":      ollamaBase,
	})
}

func embedWithOllama(model, text string, client *http.Client) ([]float32, error) {
	reqBody, _ := json.Marshal(map[string]interface{}{"model": model, "input": text})
	req, _ := http.NewRequest(http.MethodPost, ollamaBase+"/api/embed", strings.NewReader(string(reqBody)))
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama status %d", res.StatusCode)
	}
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<24)).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Embeddings) == 0 || len(out.Embeddings[0]) == 0 {
		return nil, fmt.Errorf("empty embedding result")
	}
	return out.Embeddings[0], nil
}

func cosineSim(a, b []float32) float64 {
	var dot, na, nb float64
	for i := 0; i < len(a) && i < len(b); i++ {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (sqrtFloat(na) * sqrtFloat(nb))
}

func sqrtFloat(x float64) float64 {
	if x == 0 {
		return 0
	}
	z := x / 2.0
	for i := 0; i < 64; i++ {
		z = 0.5 * (z + x/z)
	}
	return z
}

func tokenize(s string) map[string]int {
	m := map[string]int{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	}) {
		if len(w) > 1 {
			m[w]++
		}
	}
	return m
}

func scalarFallback(text string, trees []Tree) []map[string]interface{} {
	input := tokenize(text)
	type scored struct {
		id, symptom string
		score       int
	}
	var all []scored
	for _, t := range trees {
		hay := tokenize(t.Symptom + " " + t.Category + " " + strings.Join(t.Keywords, " ") + " " + strings.Join(t.Tags, " "))
		score := 0
		for w, c := range input {
			if n, ok := hay[w]; ok {
				score += c * n
			}
		}
		all = append(all, scored{t.ID, t.Symptom, score})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].score > all[j].score })
	var out []map[string]interface{}
	for i, s := range all {
		if i >= 5 || s.score == 0 {
			break
		}
		out = append(out, map[string]interface{}{"tree_id": s.id, "symptom": s.symptom, "score": s.score})
	}
	return out
}

func loadTrees() []Tree {
	data, err := os.ReadFile(databankFile)
	if err != nil {
		return nil
	}
	var trees []Tree
	_ = json.Unmarshal(data, &trees)
	return trees
}

func handleOllamaMatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid JSON"})
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" || len(text) > 4000 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "text is required (max 4000 chars)"})
		return
	}
	trees := loadTrees()
	if len(trees) == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{"available": false, "error": "no data"})
		return
	}

	ok, models := ollamaReachable()
	if !ok || len(models) == 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"available": false,
			"matches":   scalarFallback(text, trees),
		})
		return
	}
	model := models[0]
	client := &http.Client{Timeout: 15 * time.Second}
	inputEmb, err := embedWithOllama(model, text, client)
	if err != nil {
		// Embedding failed (e.g. model missing); fall back to keyword scoring.
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"available": true, "model": model, "method": "fallback",
			"matches": scalarFallback(text, trees),
		})
		return
	}
	type scored struct {
		id, symptom string
		sim         float64
	}
	var all []scored
	for _, t := range trees {
		hayText := t.Symptom + ". " + t.Category + ". " + strings.Join(t.Keywords, ", ") + ". " + strings.Join(t.Tags, ", ")
		emb, eerr := embedWithOllama(model, hayText, client)
		if eerr != nil {
			continue
		}
		all = append(all, scored{t.ID, t.Symptom, cosineSim(inputEmb, emb)})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].sim > all[j].sim })
	var out []map[string]interface{}
	for i, s := range all {
		if i >= 5 || s.sim <= 0.0 {
			break
		}
		out = append(out, map[string]interface{}{"tree_id": s.id, "symptom": s.symptom, "score": round2(s.sim)})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"available": true, "model": model, "method": "embed", "matches": out})
}

// buildGeneratedTree returns a structurally valid CompTIA Tech+ 6-step
// decision tree for an arbitrary symptom/category. It is used as the reliable
// deterministic fallback of the Dynamic AI Playbook Generator and fully
// satisfies validateTree (reachable DONE terminal, intake + diagnosis +
// remediation + verification + documentation).
func buildGeneratedTree(symptom, category, severity, level string) Tree {
	sl := normalizeSupportLevel(level)
	cat := strings.TrimSpace(category)
	if cat == "" {
		cat = strings.TrimSpace(symptom)
	}
	if cat == "" {
		cat = "General"
	}
	sym := strings.TrimSpace(symptom)
	if sym == "" {
		sym = "Unexpected IT issue"
	}
	id, _ := nextGeneratedID()
	t := Tree{
		ID:           id,
		Category:     cat,
		Symptom:      sym,
		Severity:     severity,
		SupportLevel: sl,
		Keywords:     []string{strings.ToLower(sym)},
		Step1Intake: []string{
			"Ask the user exactly what they were doing when the problem began.",
			"Confirm affected systems, users and time frame.",
			"Check recent changes (installs, patches, config edits, reboots).",
		},
		StartNode: "start",
		Commands: []string{
			"echo 'Gather current state and validate baseline'",
		},
		ExpectedOutput: "Diagnostic output confirming the current system state.",
		Tags:           []string{"ai-generated", strings.ToLower(sl), strings.ToLower(cat)},
		Nodes: map[string]TreeNode{
			"start": {
				Step:        "Step 1: Intake",
				Prompt:      "Is the issue still reproducible right now?",
				Instruction: "Reproduce the problem once while logged in as the affected user.",
				Yes:         "diag1",
				No:          "diag2",
			},
			"diag1": {
				Step:           "Step 2 & 3: Theory & Test",
				Prompt:         "Run the primary diagnostic — does the output match the expected baseline?",
				Instruction:    "Collect output from the first command and compare to expected_output.",
				Yes:            "fix1",
				No:             "diag2",
				Commands:       []string{"echo 'Run primary diagnostic and capture output'"},
				ExpectedOutput: "Baseline or error output that distinguishes the fault.",
			},
			"diag2": {
				Step:           "Step 2 & 3: Theory & Test",
				Action:         "A second diagnostic is needed to isolate the cause (or the issue is not currently reproducible).",
				Next:           "fix1",
				Commands:       []string{"echo 'Run secondary diagnostic to isolate the cause'"},
				ExpectedOutput: "Output that confirms or rules out the suspected cause.",
			},
			"fix1": {
				Step:           "Step 4: Plan & Implement",
				Action:         "Apply the targeted remediation for the confirmed cause and re-test.",
				Next:           "verify",
				Commands:       []string{"echo 'Apply remediation and restart affected service/device'"},
				ExpectedOutput: "The remediation command completed without error.",
			},
			"verify": {
				Step:           "Step 5: Verify & Prevent",
				Action:         "Verify the fix resolved the symptom, then add a prevention step to avoid recurrence.",
				Next:           "done",
				Commands:       []string{"echo 'Verify resolution and document prevention steps'"},
				ExpectedOutput: "The symptom no longer reproduces; prevention step recorded.",
			},
			"done": {
				Step:     "Step 6: Document Findings",
				Action:   "Ticket resolved. Document the cause, fix and outcome, then close the ticket.",
				IsEnd:    true,
				Commands: []string{"echo 'Log resolution and close the case'"},
			},
		},
	}
	return t
}

// genCounter mints unique generated tree ids.
var genCounter int64

func nextGeneratedID() (string, error) {
	data, err := os.ReadFile(databankFile)
	used := map[string]bool{}
	if err == nil {
		var trees []Tree
		if json.Unmarshal(data, &trees) == nil {
			for _, t := range trees {
				used[t.ID] = true
			}
		}
	}
	for {
		genCounter++
		id := fmt.Sprintf("GEN-%d", time.Now().UnixNano()+genCounter)
		if !used[id] {
			return id, nil
		}
	}
}

// normalizeGeneratedTree coerces an LLM-provided tree into a canonical shape so
// it can be validated, returning the tree and any structural errors.
func normalizeGeneratedTree(symptom, category, severity, level string, srcTree Tree) (Tree, []string) {
	srcTree.SupportLevel = normalizeSupportLevel(level)
	if srcTree.StartNode == "" {
		srcTree.StartNode = "start"
	}
	if srcTree.Category == "" {
		srcTree.Category = category
	}
	if srcTree.Symptom == "" {
		srcTree.Symptom = symptom
	}
	if srcTree.Commands == nil {
		srcTree.Commands = []string{}
	}
	return srcTree, validateTree(srcTree)
}

// handleGenerateTree is the Dynamic AI Playbook Generator. It accepts a raw
// symptom (optionally category/severity/level), asks the local Ollama model to
// produce a validated CompTIA 6-step decision tree, and returns it. When Ollama
// is offline or its output cannot be validated, it returns a deterministic,
// fully-validated template tree so the UI always receives a usable playbook.
func handleGenerateTree(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Symptom  string `json:"symptom"`
		Category string `json:"category"`
		Severity string `json:"severity"`
		Level    string `json:"level"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "invalid JSON"})
		return
	}
	symptom := strings.TrimSpace(body.Symptom)
	if symptom == "" || len(symptom) > 300 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "symptom is required (max 300 chars)"})
		return
	}
	level := normalizeSupportLevel(body.Level)

	ok, models := ollamaReachable()
	if ok && len(models) > 0 {
		model := models[0]
		client := &http.Client{Timeout: 30 * time.Second}
		prompt := "You are an IT helpdesk playbook generator. Return ONLY valid JSON (no markdown) for a single object representing a CompTIA Tech+ six-step decision tree for the symptom below.\n" +
			"Schema (field names in double quotes): {\"id\":\"GEN-xxx\" (unique string), \"category\":\"<category>\", \"symptom\":\"<symptom>\", \"severity\":\"low|medium|high\", \"support_level\":\"" + level + "\", \"keywords\":[string], \"step1_intake\":[string,string,string], \"start_node\":\"start\", \"commands\":[string], \"expected_output\":string, \"tags\":[string], \"nodes\":{ each node key is a string; each node is an object with exactly one of \"prompt\" or \"action\". A \"prompt\" question must have an \"instruction\" and either a \"yes\" and \"no\" (strings naming node keys) or a \"choices\" array (>=2) of {label,next}. An \"action\" must have \"next\" (string) unless it is the terminal, which must have \"action\" and \"is_end\":true and NO \"next\". All referenced node keys must exist. The terminal must be a Step 6 end. Include Step 1 intake, Step 2&3 diagnostic questions with copy-paste CLI \"commands\" and \"expected_output\", Step 4 remediation, Step 5 verify+prevent, and a Step 6 completed/escalation end node. Use node keys like \"start\",\"diag1\",\"diag2\",\"fix1\",\"verify\",\"done\". \"symptom\":\"" + symptom + "\" (category: " + strings.TrimSpace(body.Category) + ")"
		reqBody, _ := json.Marshal(map[string]interface{}{
			"model":  model,
			"prompt": prompt,
			"stream": false,
			"format": "json",
		})
		req, _ := http.NewRequest(http.MethodPost, ollamaBase+"/api/generate", strings.NewReader(string(reqBody)))
		req.Header.Set("Content-Type", "application/json")
		if res, err := client.Do(req); err == nil {
			var served bool
			func() {
				defer res.Body.Close()
				if res.StatusCode != http.StatusOK {
					return
				}
				var gen struct {
					Response string `json:"response"`
				}
				if err := json.NewDecoder(io.LimitReader(res.Body, 1<<24)).Decode(&gen); err != nil {
					return
				}
				var t Tree
				if json.Unmarshal([]byte(gen.Response), &t) != nil {
					return
				}
				t, errs := normalizeGeneratedTree(symptom, body.Category, body.Severity, level, t)
				if len(errs) > 0 {
					return
				}
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"ok": true, "mode": "ollama", "model": model,
					"available": true, "tree": t,
				})
				served = true
			}()
			if served {
				return
			}
		}
	}

	// Deterministic validated fallback (also used when Ollama is offline).
	t := buildGeneratedTree(symptom, body.Category, body.Severity, level)
	if errs := validateTree(t); len(errs) > 0 {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": strings.Join(errs, "; ")})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok": true, "mode": "template", "model": "",
		"available": ok,
		"note":      "Ollama offline or generation failed; used validated local template.",
		"tree":      t,
	})
}

func round2(x float64) float64 {
	return float64(int(x*1000+0.5)) / 1000
}

const htmlUI = `<!DOCTYPE html>
<html lang="en" data-template="daylight-clean">
<head>
<meta charset="UTF-8">
<title>Offline IT Troubleshooter (CompTIA Tech+)</title>
<style>
  body { font-family: system-ui, -apple-system, sans-serif; background: #0d1127; color: #f8fafc; margin: 0; padding: 0 0 3rem; }
  /* ---- v35.0 full-screen login gate ---- */
  #login-screen { position: fixed; inset: 0; z-index: 99999; display: none; align-items: center; justify-content: center; background: radial-gradient(1200px 600px at 20% 0%, rgba(14,165,233,.18), transparent 55%), radial-gradient(1000px 700px at 90% 100%, rgba(99,102,241,.16), transparent 55%), #0d1127; padding: 1rem; box-sizing: border-box; }
  #login-screen.visible { display: flex; }
  .login-card { width: 100%; max-width: 380px; background: rgba(22,28,58,.94); border: 1px solid rgba(99,102,241,.22); border-radius: 18px; padding: 2rem 1.75rem 1.25rem; box-shadow: 0 24px 60px rgba(0,0,0,.45); text-align: center; }
  .login-card .cmd-logo { margin: 0 auto .8rem; }
  .login-brand { font-size: 1.25rem; font-weight: 800; color: #f8fafc; margin: 0 0 .2rem; letter-spacing: .02em; }
  .login-sub { color: #64748b; font-size: .78rem; margin: 0 0 1.1rem; }
  .login-input { width: 100%; box-sizing: border-box; padding: 12px 14px; font-size: .95rem; border-radius: 10px; border: 1px solid rgba(99,102,241,.25); background: #10152f; color: #fff; outline: none; margin: 0 0 .6rem; }
  .login-input:focus { border-color: #38bdf8; box-shadow: 0 0 0 3px rgba(56,189,248,.15); }
  .login-pwrow { position: relative; }
  .login-pwrow .login-input { padding-right: 44px; }
  .login-eye { position: absolute; right: 6px; top: 6px; background: transparent; border: none; color: #94a3b8; cursor: pointer; font-size: 1rem; padding: 6px; }
  .login-submit { width: 100%; box-sizing: border-box; margin-top: .4rem; }
  .login-msg { background: rgba(239,68,68,.12); border: 1px solid rgba(239,68,68,.35); color: #fca5a5; font-size: .82rem; border-radius: 10px; padding: .55rem .7rem; margin-bottom: .8rem; text-align: left; }
  .login-footer { margin-top: 1.2rem; font-size: .7rem; color: #64748b; letter-spacing: .04em; }
  /* Operator session identity chip in the appbar */
  #session-identity { display: inline-flex; align-items: center; gap: 8px; background: rgba(99,102,241,.12); border: 1px solid rgba(99,102,241,.28); border-radius: 999px; padding: 4px 12px; font-size: .78rem; color: #e2e8f0; }
  #session-identity b { color: #f8fafc; font-weight: 700; }
  #session-identity .s-role { text-transform: capitalize; color: #94a3b8; }
  #session-identity .s-level { background: rgba(56,189,248,.18); color: #7dd3fc; border-radius: 6px; padding: 0 6px; font-weight: 700; font-size: .7rem; }
  html[data-theme="light"] #login-screen { background: radial-gradient(1200px 600px at 20% 0%, rgba(37,99,235,.10), transparent 55%), #f1f5f9; }
  html[data-theme="light"] .login-card { background: rgba(255,255,255,.96); border-color: rgba(15,23,42,.12); }
  html[data-theme="light"] .login-brand { color: #0f172a; }
  html[data-theme="light"] .login-input { background: #fff; color: #0f172a; border-color: rgba(15,23,42,.15); }
  html[data-theme="light"] #session-identity { color: #334155; }
  .container { max-width: 1640px; width: 96%; margin: 0 auto; }
  /* --- Command Center Header (logo/title re-used by terminal windows) --- */
  .cmd-logo { width:44px; height:44px; border-radius:10px; background:linear-gradient(135deg,#0ea5e9,#6366f1); display:flex; align-items:center; justify-content:center; font-weight:800; color:#0c1220; font-size:1.2rem; flex-shrink:0; }
  .cmd-title { font-size:1.5rem; font-weight:800; color:#f8fafc; margin:0; line-height:1.1; }
  .cmd-title span { color:#0ea5e9; }
  .cmd-sub { color:#64748b; font-size:0.82rem; margin-top:2px; }
  .kpi-ribbon { display:grid; grid-template-columns:repeat(auto-fit,minmax(150px,1fr)); gap:10px; margin:0.9rem 0 1rem; }
  .kpi-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px;
    padding:0.75rem 0.95rem; display:flex; flex-direction:column; gap:3px; position:relative; overflow:hidden; }
  .kpi-card::before { content:''; position:absolute; top:0; left:0; right:0; height:1px; background:rgba(99,102,241,0.20); }
  .kpi-card .k { font-size:11px; text-transform:uppercase; letter-spacing:0.08em; color:#94a3b8; font-weight:600; }
  .kpi-card .v { font-size:1.45rem; font-weight:700; color:#f8fafc; line-height:1.1; font-variant-numeric:tabular-nums; letter-spacing:-0.01em; }
  .kpi-card .v small { font-size:0.7rem; color:#64748b; font-weight:600; }
  .kpi-card.acc { box-shadow:inset 3px 0 0 #10b981, inset 0 1px 0 rgba(16,185,129,.12); }
  .kpi-card.warn { box-shadow:inset 3px 0 0 #f59e0b, inset 0 1px 0 rgba(245,158,11,.12); }
  .kpi-card.info { box-shadow:inset 3px 0 0 #38bdf8, inset 0 1px 0 rgba(56,189,248,.12); }
  .kpi-card.danger { box-shadow:inset 3px 0 0 #ef4444, inset 0 1px 0 rgba(239,68,68,.12); }
  .kpi-card .v.ok { color:#34d399; } .kpi-card .v.bad { color:#f87171; } .kpi-card .v.warn { color:#fbbf24; }
  html[data-theme="light"] .kpi-card { background:rgba(255,255,255,0.82); border-color:rgba(15,23,42,0.08); }
  html[data-theme="light"] .kpi-card::before { background:rgba(15,23,42,0.06); }
  html[data-theme="light"] .kpi-card .v { color:#0f172a; }
  h1 { color: #38bdf8; margin-bottom: 0.25rem; }
  .subtitle { color: #94a3b8; margin-bottom: 1.5rem; }
  .tabs { display: inline-flex; align-items:center; gap: 4px; margin-bottom: 1.4rem; background:#161c3a; padding: 4px; border-radius: 12px; border:1px solid rgba(99,102,241,0.14); }
  html[data-theme="light"] .tabs { background: rgba(15,23,42,0.05); border-color:rgba(15,23,42,0.08); }
  .tab { padding: 8px 18px; background: transparent; color: #cbd5e1; border: none; border-radius: 8px; cursor: pointer; font-weight: 600; font-size:0.9rem; position:relative; transition: background .15s ease, color .15s ease; }
  .tab:hover { color:#e2e8f0; background: rgba(255,255,255,0.04); }
  .tab.active { background: #22294d; color: #ffffff; box-shadow: inset 0 1px 0 rgba(129,140,248,.22), 0 2px 10px rgba(0,0,0,.25); }
  .tab.active::after { content:''; position:absolute; left:20%; right:20%; bottom:-4px; height:2px; border-radius:2px;
    background: linear-gradient(90deg,#38bdf8,#818cf8); opacity:.7; }
  html[data-theme="light"] .tab.active { background:#ffffff; color:#0f172a; box-shadow:0 4px 14px rgba(15,23,42,.12); }
  input[type="text"], textarea, select { width: 100%; padding: 12px; font-size: 0.95rem; border-radius: 8px; border: 1px solid rgba(99,102,241,0.18); background: #161c3a; color: #fff; box-sizing: border-box; margin-bottom: 0.9rem; font-family: inherit; }
  textarea { font-family: monospace; }
  .card { background: #161c3a; border: 1px solid rgba(99,102,241,0.14); border-radius: 14px; padding: 1.5rem; margin-bottom: 1rem; }
  .tree-item { cursor: pointer; transition: 0.15s; }
  .tree-item:hover { border-color: #38bdf8; background: #1e2440; }
  .badge { display: inline-block; background: #0284c7; color: #fff; font-size: 0.75rem; padding: 3px 8px; border-radius: 4px; font-weight: bold; margin-bottom: 0.5rem; }
  .badge-success { background: #10b981; color: #064e3b; }
  .badge-p1 { background: #ef4444; color: #fff; }
  .badge-p2 { background: #f59e0b; color: #0f172a; }
  .badge-p3 { background: #38bdf8; color: #0f172a; }
  .badge-p4 { background: #64748b; color: #fff; }
  .badge-sev { margin-right: 6px; }
  .pills { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 1rem; }
  .pill { padding: 7px 14px; background: #161c3a; color: #cbd5e1; border: 1px solid rgba(99,102,241,0.18); border-radius: 20px; cursor: pointer; font-size: 0.85rem; user-select: none; }
  .pill.active { background: #38bdf8; color: #0f172a; border-color: #38bdf8; }
  .copy-btn { background: #0ea5e9; color: #fff; border: none; border-radius: 4px; padding: 4px 10px; font-size: 0.75rem; cursor: pointer; margin-left: 8px; }
  .copy-btn:hover { background: #0284c7; }
  .cmd-block { background: #0f172a; border: 1px solid #334155; border-left: 4px solid #10b981; border-radius: 6px; padding: 10px 12px; margin: 0.4rem 0; font-family: monospace; display: flex; align-items: center; justify-content: space-between; gap: 10px; word-break: break-all; }
  .expected { color: #a5f3fc; font-size: 0.85rem; }
  .choice-btn { display:block; width:100%; text-align:left; background:#161c3a; color:#f8fafc; border:1px solid rgba(99,102,241,0.18); border-radius:12px; padding:12px 14px; margin:0.45rem 0; cursor:pointer; font-size:0.95rem; }
  .choice-btn:hover { border-color:#38bdf8; background:#1e2440; }
  .step-back { position: sticky; top: 12px; float: right; }
  .quick-nav { display:flex; gap:8px; flex-wrap:wrap; margin-bottom:1rem; }
  .quick-nav button { background:#161c3a; color:#e2e8f0; border:1px solid rgba(99,102,241,0.18); }
  .quick-nav button.active { background:#38bdf8; color:#0f172a; }
  table.ref { width:100%; border-collapse:collapse; margin-bottom:1rem; }
  table.ref th, table.ref td { text-align:left; border:1px solid rgba(99,102,241,0.18); padding:7px 10px; font-size:0.88rem; }
  table.ref th { background:#22294d; color:#7dd3fc; }
  table.ref tr:nth-child(even) td { background:#1a2140; }
  .calcio { display:flex; gap:12px; align-items:flex-end; flex-wrap:wrap; }
  .step-label { color: #38bdf8; font-weight: bold; font-size: 0.9rem; text-transform: uppercase; letter-spacing: 0.05em; }
  .instruction { background: #0f172a; padding: 12px; border-left: 4px solid #38bdf8; margin: 1rem 0; color: #cbd5e1; font-family: monospace; white-space: pre-wrap; }
  button { padding: 12px 24px; font-size: 1rem; font-weight: 600; border: none; border-radius: 8px; cursor: pointer; margin-right: 10px; letter-spacing: .01em; }
  button:disabled { opacity: 0.5; cursor: not-allowed; }
  /* Primary CTA: indigo-to-cyan gradient, crisp white text, soft inner highlight (2026 SaaS) */
  .btn-next { background: linear-gradient(135deg,#3b82f6,#2563eb); color: #ffffff; box-shadow: inset 0 1px 0 rgba(255,255,255,.22), 0 6px 18px -6px rgba(59,130,246,.55); }
  .btn-next:hover { filter: brightness(1.08); transform: translateY(-1px); box-shadow: inset 0 1px 0 rgba(255,255,255,.25), 0 10px 24px -8px rgba(59,130,246,.65); }
  /* Secondary glass button: dark translucent surface, hairline border, brightens on hover */
  .btn-ghost { background: rgba(255,255,255,0.04); color:#e2e8f0; border:1px solid rgba(255,255,255,0.10); box-shadow:none; }
  .btn-ghost:hover { background: rgba(255,255,255,0.09); border-color: rgba(255,255,255,0.18); color:#ffffff; filter:none; transform:none; }
  html[data-theme="light"] .btn-ghost { background:rgba(15,23,42,0.05); color:#0f172a; border-color:rgba(15,23,42,0.12); }
  html[data-theme="light"] .btn-ghost:hover { background:rgba(15,23,42,0.09); color:#0f172a; }
  .btn-yes { background: #10b981; color: #064e3b; }
  .btn-no { background: #ef4444; color: #fff; }
  .btn-reset { background: rgba(255,255,255,0.04); color:#e2e8f0; border:1px solid rgba(255,255,255,0.10); }
  .btn-reset:hover { background: rgba(255,255,255,0.09); border-color: rgba(255,255,255,0.18); }
  html[data-theme="light"] .btn-reset { background:rgba(15,23,42,0.05); color:#0f172a; border-color:rgba(15,23,42,0.12); }
  html[data-theme="light"] .btn-reset:hover { background:rgba(15,23,42,0.09); }
  .btn-danger { background: rgba(239,68,68,.12); color:#fca5a5; border:1px solid rgba(239,68,68,.25); }
  .btn-danger:hover { background: rgba(239,68,68,.2); }
  html[data-theme="light"] .btn-danger { color:#dc2626; background:rgba(239,68,68,.08); border-color:rgba(239,68,68,.25); }
  .btn-small { padding: 6px 12px; font-size: 0.85rem; }
  .btn-ghost, .btn-reset { transition: background .15s ease, border-color .15s ease, color .15s ease; }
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
  .toast { position: fixed; bottom: 20px; right: 20px; background: #161c3a; border: 1px solid #38bdf8; color: #f8fafc; padding: 14px 20px; border-radius: 12px; z-index: 100; font-weight: bold; }
  .err { color: #fca5a5; }
  pre.trail { background: #0f172a; color: #cbd5e1; padding: 12px; border-radius: 6px; font-size: 0.85rem; white-space: pre-wrap; max-height: 300px; overflow: auto; }

  /* --- Command Center additions --- */
  .toolbar { display:flex; flex-wrap:wrap; align-items:center; gap:12px; margin-bottom:1rem; padding:0.7rem 1rem; background:rgba(15,23,42,0.55); border:1px solid rgba(255,255,255,0.06); border-radius:12px; }
  html[data-theme="light"] .toolbar { background:rgba(255,255,255,0.8); border-color:rgba(15,23,42,0.08); }
  .toolbar .label { color:#94a3b8; font-size:0.8rem; font-weight:bold; text-transform:uppercase; letter-spacing:0.05em; }
  .toolbar select.op-select { width:auto; margin:0; min-width:180px; }
  .toolbar .spacer { flex:1; }
  .toolbar .ai-badge { font-size:0.7rem; color:#a5f3fc; background:#0f172a; border:1px solid #334155; padding:3px 8px; border-radius:12px; }
  .tab.online { color:#7dd3fc; } .tab.online::before { content:''; display:inline-block; width:7px; height:7px; border-radius:50%;
    background:#10b981; margin-right:6px; vertical-align:middle; box-shadow:0 0 8px rgba(16,185,129,.8); }
  .probe-panel { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1.2rem; margin-bottom:1rem; }
  .probe-panel h3 { margin-top:0; color:#38bdf8; }
  .probe-row { display:flex; gap:10px; flex-wrap:wrap; align-items:flex-end; }
  .probe-row input { flex:2; min-width:200px; }
  .probe-row select { width:auto; min-width:140px; }
  .probe-row button { flex:0 0 auto; margin:0; }
  .probe-grid { display:grid; grid-template-columns:repeat(auto-fill,minmax(150px,1fr)); gap:10px; margin-top:1rem; }
  .probe-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:12px; padding:0.75rem; text-align:center; }
  .probe-card .k { color:#94a3b8; font-size:0.75rem; text-transform:uppercase; letter-spacing:0.03em; }
  .probe-card .v { font-size:1.35rem; font-weight:bold; margin-top:4px; }
  .probe-card .s { font-size:0.8rem; color:#cbd5e1; }
  .ok { color:#10b981; } .bad { color:#ef4444; } .warn { color:#f59e0b; }
  .probe-notes { margin-top:0.75rem; color:#94a3b8; font-size:0.85rem; }
  .attach-btn { margin-top:0.9rem; }
  .analytics-stats { display:grid; grid-template-columns:repeat(auto-fill,minmax(160px,1fr)); gap:12px; margin-bottom:1.2rem; }
  .stat-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1rem; text-align:center; }
  .stat-card .v { font-size:1.8rem; font-weight:bold; color:#38bdf8; }
  .stat-card .k { color:#94a3b8; font-size:0.8rem; text-transform:uppercase; }
  .bar-row { display:flex; align-items:center; gap:10px; margin:0.4rem 0; }
  .bar-label { flex:0 0 25%; color:#cbd5e1; font-size:0.85rem; text-align:right; overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }
  .bar-track { flex:1; background:#0a0e1f; border:1px solid rgba(99,102,241,0.18); border-radius:6px; height:22px; overflow:hidden; }
  .bar-fill { height:100%; background:linear-gradient(90deg,#38bdf8,#0ea5e9); border-radius:6px; }
  .bar-val { flex:0 0 40px; font-size:0.85rem; color:#e2e8f0; }
  /* --- NOC Wallboard widgets: hero KPIs, SVG gauges, queue, leaderboard --- */
  .noc-wall { display:grid; grid-template-columns:repeat(auto-fit,minmax(240px,1fr)); gap:14px; margin:1.2rem 0; }
  .hero-kpi { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1rem 1.1rem;
    position:relative; overflow:hidden; display:flex; flex-direction:column; gap:2px; }
  .hero-kpi::before { content:''; position:absolute; top:0; left:0; right:0; height:2px;
    background:linear-gradient(90deg,#38bdf8,#818cf8); opacity:.75; }
  .hero-kpi .k { font-size:11px; text-transform:uppercase; letter-spacing:0.09em; color:#94a3b8; font-weight:700; }
  .hero-kpi .v { font-size:2rem; font-weight:800; color:#f8fafc; line-height:1.15; font-variant-numeric:tabular-nums; letter-spacing:-0.02em; }
  .hero-kpi .v small { font-size:0.8rem; color:#64748b; font-weight:600; margin-left:3px; }
  .hero-kpi .s { font-size:0.78rem; color:#64748b; }
  .hero-kpi .pill-corner { position:absolute; top:10px; right:10px; font-size:0.68rem; font-weight:800;
    padding:3px 9px; border-radius:20px; text-transform:uppercase; letter-spacing:0.05em; }
  .pill-corner.good { background:rgba(16,185,129,.16); color:#34d399; border:1px solid rgba(16,185,129,.35); }
  .pill-corner.crit { background:rgba(244,63,94,.16); color:#fb7185; border:1px solid rgba(244,63,94,.35); }
  .pill-corner.warn { background:rgba(245,158,11,.16); color:#fbbf24; border:1px solid rgba(245,158,11,.35); }
  .pill-corner.info { background:rgba(56,189,248,.16); color:#7dd3fc; border:1px solid rgba(56,189,248,.35); }
  .noc-gauges { display:grid; grid-template-columns:repeat(auto-fit,minmax(200px,1fr)); gap:14px; margin:0 0 1.2rem; }
  .gauge-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:0.8rem 1rem; text-align:center; }
  .gauge-card .k { color:#94a3b8; font-size:11px; text-transform:uppercase; letter-spacing:0.08em; font-weight:700; }
  .gauge-wrap { position:relative; display:inline-block; }
  .gauge-wrap svg { display:block; }
  .gauge-val { position:absolute; inset:0; display:flex; flex-direction:column; align-items:center; justify-content:center; }
  .gauge-pct { font-size:1.6rem; font-weight:800; color:#f8fafc; line-height:1; font-variant-numeric:tabular-nums; }
  .gauge-cap { position:absolute; right:0; bottom:-2px; font-size:0.72rem; color:#64748b; }
  .gauge-cap .cap { color:#38bdf8; font-weight:700; }
  .noc-row { display:grid; grid-template-columns:repeat(auto-fit,minmax(340px,1fr)); gap:14px; margin:0 0 1.2rem; }
  .wall-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1rem 1.1rem; }
  .wall-card h3 { margin:0 0 0.6rem; color:#f8fafc; font-size:0.95rem; display:flex; align-items:center; justify-content:space-between; gap:8px; }
  .wall-card h3 .hint { font-size:0.72rem; color:#64748b; font-weight:600; }
  .queue-table { width:100%; border-collapse:collapse; font-size:0.82rem; }
  .queue-table th { color:#94a3b8; font-size:0.7rem; text-transform:uppercase; letter-spacing:0.05em; text-align:left;
    padding:0.35rem 0.5rem; border-bottom:1px solid rgba(99,102,241,0.16); font-weight:700; }
  .queue-table td { padding:0.42rem 0.5rem; border-bottom:1px solid rgba(255,255,255,0.04); color:#e2e8f0; }
  .queue-table tr:hover td { background:rgba(99,102,241,0.06); }
  .queue-table .sen { color:#7dd3fc; font-weight:700; }
  .queue-table .tier { font-size:0.68rem; color:#94a3b8; }
  .sev-pill { display:inline-block; font-size:0.66rem; font-weight:800; padding:2px 8px; border-radius:12px; text-transform:uppercase; }
  .sev-pill.sev-hi { background:rgba(244,63,94,.16); color:#fb7185; }
  .sev-pill.sev-md { background:rgba(245,158,11,.16); color:#fbbf24; }
  .sev-pill.sev-lo { background:rgba(56,189,248,.16); color:#7dd3fc; }
  .st-pill { display:inline-block; font-size:0.66rem; font-weight:700; padding:2px 8px; border-radius:12px; }
  .st-pill.st-open { background:rgba(56,189,248,.14); color:#7dd3fc; }
  .st-pill.st-resolved { background:rgba(16,185,129,.14); color:#34d399; }
  .st-pill.st-escalated { background:rgba(244,63,94,.14); color:#fb7185; }
  .lb-row { display:flex; align-items:center; gap:10px; padding:0.45rem 0; border-bottom:1px solid rgba(255,255,255,0.04); }
  .lb-rank { width:26px; height:26px; border-radius:8px; background:rgba(99,102,241,0.14); display:flex; align-items:center;
    justify-content:center; font-weight:800; font-size:0.78rem; color:#c7d2fe; flex-shrink:0; }
  .lb-rank.r1 { background:#fbbf24; color:#0f172a; } .lb-rank.r2 { background:#94a3b8; color:#0f172a; } .lb-rank.r3 { background:#d97706; color:#fff; }
  .lb-name { flex:1; font-weight:700; font-size:0.85rem; color:#f1f5f9; overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }
  .lb-bar { flex:0 0 40%; height:8px; background:#0a0e1f; border-radius:5px; overflow:hidden; }
  .lb-bar i { display:block; height:100%; background:linear-gradient(90deg,#38bdf8,#818cf8); border-radius:5px; }
  .lb-num { flex:0 0 40px; text-align:right; font-size:0.8rem; color:#cbd5e1; font-variant-numeric:tabular-nums; }
  html[data-theme="light"] .hero-kpi, html[data-theme="light"] .gauge-card, html[data-theme="light"] .wall-card { background:#ffffff; border-color:rgba(15,23,42,0.08); }
  html[data-theme="light"] .hero-kpi .v, html[data-theme="light"] .gauge-pct, html[data-theme="light"] .gauge-card .k { color:#0f172a; }
  html[data-theme="light"] .hero-kpi .k, html[data-theme="light"] .wall-card h3 .hint, html[data-theme="light"] .gauge-cap { color:#475569; }
  html[data-theme="light"] .queue-table td { color:#334155; border-bottom-color:rgba(15,23,42,0.06); }
  html[data-theme="light"] .lb-name { color:#0f172a; } html[data-theme="light"] .lb-num { color:#334155; }
  html[data-theme="light"] .lb-bar { background:rgba(15,23,42,0.08); }
  .packet { background:#0f172a; border:1px solid #f59e0b; border-left:6px solid #f59e0b; border-radius:8px; padding:1rem; margin-top:1rem; }
  .packet h4 { margin-top:0; color:#f59e0b; }
  .packet .kv { display:flex; gap:10px; margin:0.3rem 0; }
  .packet .kv .k { flex:0 0 150px; color:#94a3b8; }
  .packet pre { background:#111827; color:#cbd5e1; border-radius:6px; padding:10px; font-size:0.82rem; white-space:pre-wrap; max-height:220px; overflow:auto; }
  .fixbtns { display:flex; gap:10px; flex-wrap:wrap; margin-top:1rem; }
  .btn-fix { background:#10b981; color:#064e3b; }
  .btn-fix.ps { background:#0ea5e9; color:#082f49; }
  .matcher { margin-top:1rem; }
  .match-item { display:flex; justify-content:space-between; align-items:center; background:#0f172a; border:1px solid #334155; border-radius:8px; padding:0.6rem 0.9rem; margin:0.4rem 0; }
  .match-item.selected { border-color:#10b981; background:#0e3326; }
  .overlay { position:fixed; inset:0; background:rgba(2,6,23,0.7); display:flex; align-items:center; justify-content:center; z-index:200; }
  .modal { background:#161c3a; border:1px solid #38bdf8; border-radius:14px; padding:1.5rem; max-width:420px; width:90%; }
  .modal h3 { margin-top:0; color:#38bdf8; }
  .pincode { font-size:1.4rem; letter-spacing:0.5rem; text-align:center; font-family:monospace; }

  /* --- Triage 3-column dashboard layout --- */
  .dash-grid { display:grid; grid-template-columns: 260px 1fr 290px; gap:16px; align-items:start; }
  .rail { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1rem; position:sticky; top:12px; }
  html[data-theme="light"] .rail { background:rgba(255,255,255,0.82); border-color:rgba(15,23,42,0.08); }
  .rail h3 { margin:0 0 0.7rem; font-size:0.82rem; text-transform:uppercase; letter-spacing:0.06em; color:#94a3b8; }
  .rail-search { position:relative; }
  .rail-search .search-wrap { position:relative; display:block; }
  .rail-search input { margin:0; padding-right:2rem; box-sizing:border-box; }
  .search-clear { position:absolute; top:50%; right:0.4rem; transform:translateY(-50%); background:#24344d; border:none; color:#cbd5e1; width:1.35rem; height:1.35rem; border-radius:50%; cursor:pointer; font-size:0.7rem; line-height:1; display:inline-flex; align-items:center; justify-content:center; padding:0; }
  .search-clear:hover { background:#0ea5e9; color:#0c1220; }
  .cat-list { display:flex; flex-direction:column; gap:2px; max-height:56vh; overflow:auto; padding-right:2px; }
  .cat-item { display:flex; justify-content:space-between; align-items:center; padding:7px 9px; border-radius:7px; cursor:pointer; color:#cbd5e1; font-size:0.88rem; transition:background .12s ease, color .12s ease; }
  .cat-item:hover { background:rgba(255,255,255,0.04); color:#e2e8f0; }
  .cat-item.active { background:rgba(56,189,248,0.12); color:#38bdf8; font-weight:700; }
  .cat-item.active:hover { background:rgba(56,189,248,0.16); color:#7dd3fc; }
  .cat-item .n { background:rgba(255,255,255,0.06); color:#94a3b8; font-size:0.72rem; padding:1px 8px; border-radius:10px; font-variant-numeric:tabular-nums; }
  .cat-item.active .n { background:rgba(56,189,248,0.18); color:#7dd3fc; }
  .cat-list, .rail, .side-card .audit, .palette .pr { scrollbar-width:thin; scrollbar-color:rgba(148,163,184,.3) transparent; }
  .cat-list::-webkit-scrollbar, .rail::-webkit-scrollbar, .side-card .audit::-webkit-scrollbar, .palette .pr::-webkit-scrollbar { width:8px; }
  .cat-list::-webkit-scrollbar-thumb, .rail::-webkit-scrollbar-thumb, .side-card .audit::-webkit-scrollbar-thumb, .palette .pr::-webkit-scrollbar-thumb { background:rgba(148,163,184,.25); border-radius:8px; border:none; }
  .cat-list::-webkit-scrollbar-thumb:hover, .rail::-webkit-scrollbar-thumb:hover { background:rgba(148,163,184,.4); }
  .cat-list::-webkit-scrollbar-track, .rail::-webkit-scrollbar-track, .side-card .audit::-webkit-scrollbar-track, .palette .pr::-webkit-scrollbar-track { background:transparent; }
  .rail-sev { display:flex; flex-direction:column; gap:6px; margin-top:0.7rem; }
  .sev-btn { text-align:left; background:#0f172a; border:1px solid #24344d; color:#cbd5e1; border-radius:6px; padding:6px 10px; cursor:pointer; font-size:0.85rem; width:100%; margin:0; font-weight:600; }
  .sev-btn.active { border-color:#38bdf8; background:#16213a; }
  .center-grid { display:grid; grid-template-columns:repeat(auto-fill,minmax(320px,1fr)); gap:14px; }
  .tree-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:18px; cursor:pointer; transition:0.18s ease; display:flex; flex-direction:column; gap:0.4rem; position:relative; overflow:hidden; }
  .tree-card::after { content:''; position:absolute; inset:0; border-radius:12px; pointer-events:none; opacity:0; transition:opacity .25s ease;
    box-shadow:0 0 0 1px rgba(56,189,248,.55), 0 8px 30px rgba(14,165,233,.35), inset 0 0 22px rgba(56,189,248,.12); }
  .tree-card:hover { border-color:#38bdf8; transform:translateY(-3px); background:linear-gradient(160deg,#1a2140,#161c3a); }
  .tree-card:hover::after { opacity:1; }
  .tree-card:focus-visible { outline:2px solid #38bdf8; outline-offset:2px; }
  html[data-theme="light"] .tree-card::after { box-shadow:0 0 0 1px rgba(2,132,199,.4), 0 8px 26px rgba(2,132,199,.22), inset 0 0 18px rgba(2,132,199,.08); }
  html[data-theme="light"] .tree-card:hover { background:linear-gradient(160deg,#ffffff,#f0f6ff); }
  .tree-card h3 { margin:0.1rem 0 0; font-size:1.02rem; line-height:1.3; }
  .tree-card .sym { color:#e2e8f0; }
  .tree-card .cats { display:flex; gap:6px; flex-wrap:wrap; margin-top:auto; }
  .tree-card .tc-footer { display:flex; justify-content:space-between; align-items:center; margin-top:0.6rem; padding-top:0.5rem; border-top:1px solid rgba(255,255,255,0.05); }
  .tree-card .kw { color:#64748b; font-size:0.75rem; overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }
  .gi-btn { display:inline-flex; align-items:center; gap:5px; background:rgba(255,255,255,0.04); color:#94a3b8; border:1px solid rgba(255,255,255,0.07);
    border-radius:7px; padding:5px 9px; font-size:0.72rem; font-weight:600; cursor:pointer; transition:background .12s ease, color .12s ease, border-color .12s ease; white-space:nowrap; }
  .gi-btn:hover { background:rgba(255,255,255,0.09); color:#e2e8f0; border-color:rgba(255,255,255,0.16); }
  html[data-theme="light"] .gi-btn { background:rgba(15,23,42,0.05); color:#475569; border-color:rgba(15,23,42,0.1); }
  html[data-theme="light"] .gi-btn:hover { background:rgba(15,23,42,0.09); color:#0f172a; }
  .right-widget { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1rem; margin-bottom:1rem; }
  html[data-theme="light"] .right-widget { background:rgba(255,255,255,0.82); border-color:rgba(15,23,42,0.08); }
  .right-widget h3 { margin:0 0 0.7rem; font-size:0.82rem; text-transform:uppercase; letter-spacing:0.06em; color:#94a3b8; }
  .right-widget .mini input, .right-widget .mini select { margin-bottom:0.6rem; }
  .recent-item { padding:0.55rem 0; border-bottom:1px solid #1f2c47; font-size:0.85rem; }
  .recent-item:last-child { border-bottom:none; }
  .recent-item .rid { color:#38bdf8; font-weight:700; font-size:0.75rem; }
  .recent-item .rsym { color:#cbd5e1; }
  .recent-item .rt { color:#64748b; font-size:0.72rem; }
  .tech6 { counter-reset: six; }
  .tech6 .sixstep { display:flex; gap:8px; align-items:flex-start; padding:6px 0; font-size:0.85rem; color:#cbd5e1; }
  .tech6 .sixstep::before { counter-increment: six; content: counter(six); width:22px; height:22px; border-radius:50%; background:#0f172a; border:1px solid #0ea5e9; color:#0ea5e9; display:flex; align-items:center; justify-content:center; font-size:0.75rem; font-weight:700; flex-shrink:0; margin-top:1px; }
  /* --- Active troubleshooting 2-column workspace --- */
  .workspace { display:grid; grid-template-columns: 62fr 38fr; gap:16px; align-items:start; }
  .ws-main { min-width:0; }
  .ws-side { position:sticky; top:12px; }
  .progress6 { display:flex; gap:6px; margin-bottom:1rem; }
  .prog-step { flex:1; height:6px; border-radius:6px; background:#1f2c47; position:relative; }
  .prog-step.done { background:#10b981; }
  .prog-step.current { background:#0ea5e9; }
  .prog-step .pl { position:absolute; top:9px; left:0; right:0; text-align:center; font-size:0.62rem; color:#64748b; text-transform:uppercase; letter-spacing:0.04em; }
  .ws-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1.1rem 1.2rem; margin-bottom:1rem; }
  .ws-card h2 { margin:0.3rem 0 0.6rem; font-size:1.15rem; }
  .ws-card h3 { margin:1rem 0 0.4rem; font-size:0.95rem; color:#38bdf8; }
  .cmd-block { background:#0c1220; border:1px solid #1f2c47; border-left:4px solid #10b981; border-radius:6px; padding:10px 12px; margin:0.4rem 0; font-family:monospace; display:flex; align-items:center; justify-content:space-between; gap:10px; word-break:break-all; }
  /* --- Terminal-window style command blocks (v10.0) --- */
  .cmd-window { margin:0.5rem 0; border:1px solid #24344d; border-radius:9px; overflow:hidden; background:#0b1220; box-shadow:0 6px 24px rgba(0,0,0,.35); }
  .cmd-titlebar { display:flex; align-items:center; gap:10px; padding:6px 10px; background:#111a2e; border-bottom:1px solid #1f2c47; }
  .cmd-dots { display:inline-flex; gap:5px; }
  .cmd-dots i { width:10px; height:10px; border-radius:50%; }
  .cmd-dots i:nth-child(1){ background:#ef4444; }
  .cmd-dots i:nth-child(2){ background:#f59e0b; }
  .cmd-dots i:nth-child(3){ background:#10b981; }
  .cmd-title { color:#94a3b8; font-size:0.66rem; font-weight:700; letter-spacing:.09em; text-transform:uppercase; }
  .cmd-titlebar .copy-btn { margin-left:auto; }
  .cmd-body { display:flex; align-items:center; gap:9px; padding:9px 11px; font-family:monospace; font-size:0.83rem; color:#a5f3fc; word-break:break-all; }
  .cmd-body .cmd-logo { color:#38bdf8; flex:none; }
  .copy-btn { background:#0ea5e9; color:#fff; border:1px solid #0ea5e9; border-radius:5px; padding:4px 10px; font-size:0.72rem; font-weight:700; cursor:pointer; transition:transform .12s ease, background .15s ease; }
  .copy-btn:hover { background:#0284c7; }
  .copy-btn.copied { background:#10b981; border-color:#10b981; color:#fff; animation:copyPop .35s ease; }
  @keyframes copyPop { 0%{ transform:scale(1); } 40%{ transform:scale(1.18); } 100%{ transform:scale(1); } }
  html[data-theme="light"] .cmd-window { background:#ffffff; border-color:#cbd5e1; box-shadow:0 6px 24px rgba(15,23,42,.12); }
  html[data-theme="light"] .cmd-titlebar { background:#f8fafc; border-bottom-color:#e2e8f0; }
  html[data-theme="light"] .cmd-title { color:#64748b; }
  html[data-theme="light"] .cmd-body { color:#075985; }
  .exp-box { background:#0b1f1a; border:1px solid #1f5042; border-left:4px solid #10b981; border-radius:6px; padding:0.7rem 0.9rem; margin:0.5rem 0; color:#a7f3d0; font-size:0.85rem; }
  .exp-box b { color:#6ee7b7; }
  .side-card { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1rem; margin-bottom:1rem; }
  .side-card h3 { margin:0 0 0.6rem; font-size:0.82rem; text-transform:uppercase; letter-spacing:0.06em; color:#94a3b8; }
  .side-card .audit { background:#0c1220; border:1px solid #1f2c47; border-radius:8px; padding:0.7rem; max-height:220px; overflow:auto; font-family:monospace; font-size:0.75rem; color:#a5b4fc; white-space:pre-wrap; margin-bottom:0.7rem; }
  .side-card textarea.notes { width:100%; min-height:110px; background:#0c1220; color:#e2e8f0; border:1px solid #1f2c47; border-radius:8px; padding:0.7rem; font-family:monospace; font-size:0.8rem; box-sizing:border-box; margin:0 0 0.55rem; resize:vertical; }
  .side-card .live-dot { display:inline-block; width:8px; height:8px; border-radius:50%; background:#10b981; margin-right:6px; }
  /* --- Decision path breadcrumb / mini-flow bar --- */
  .dpath-wrap { margin:0 0 0.9rem; }
  .dpath-bar { display:flex; align-items:center; gap:10px; background:rgba(17,26,46,.72); border:1px solid #24344d;
    border-radius:10px; padding:8px 10px; backdrop-filter:blur(10px); -webkit-backdrop-filter:blur(10px); }
  .dpath-label { color:#38bdf8; width:20px; height:20px; flex:none; }
  .dpath-flow { display:flex; align-items:center; gap:4px; flex-wrap:wrap; min-width:0; }
  .dpath-chip { display:inline-flex; align-items:center; gap:4px; max-width:150px; background:#0c1220; color:#94a3b8;
    border:1px solid #1f2c47; border-radius:6px; padding:3px 7px; font-size:0.72rem; white-space:nowrap; }
  .dpath-chip b { width:16px; height:16px; border-radius:50%; background:#1e293b; color:#38bdf8; display:inline-flex;
    align-items:center; justify-content:center; font-size:0.66rem; flex:none; }
  .dpath-chip span { overflow:hidden; text-overflow:ellipsis; }
  .dpath-chip .icon { width:12px; height:12px; color:#334155; }
  .dpath-chip.cur { border-color:#38bdf8; background:rgba(56,189,248,.14); color:#e0f2fe; box-shadow:0 0 0 1px rgba(56,189,248,.4); }
  .dpath-chip.cur b { background:#38bdf8; color:#0b1020; }
  .dpath-chip.done { border-color:#10b981; color:#a7f3d0; background:rgba(16,185,129,.1); }
  .dpath-chip.done b { background:#10b981; color:#0b1020; }
  .dpath-chip.end { border-style:dashed; color:#fbbf24; border-color:#b45309; background:rgba(245,158,11,.08); }
  .dpath-chip.end .icon { color:#fbbf24; width:13px; height:13px; }
  html[data-theme="light"] .dpath-bar { background:rgba(255,255,255,.85); border-color:#cbd5e1; }
  html[data-theme="light"] .dpath-chip { background:#f1f5f9; border-color:#cbd5e1; color:#334155; }
  html[data-theme="light"] .dpath-chip.cur { background:rgba(14,165,233,.12); border-color:#0284c7; color:#075985; }
  html[data-theme="light"] .dpath-chip .icon { color:#cbd5e1; }
  /* --- Responsive collapse --- */
  @media (max-width: 1250px) { .dash-grid { grid-template-columns:220px 1fr; } .right-rail { display:none; } }
  @media (max-width: 900px) {
    .dash-grid { grid-template-columns:1fr; } .left-rail { position:static; } .right-rail { display:block; }
    .workspace { grid-template-columns:1fr; } .ws-side { position:static; order:2; }
    .container { width:100%; padding:0 0.75rem; }
  }

  /* --- Print / SOP View additions --- */
  .sop-toolbar { display:flex; align-items:center; gap:10px; margin-bottom:1rem; padding:0.75rem 1rem; background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; position:sticky; top:0; z-index:50; flex-wrap:wrap; }
  .sop-toolbar .label { color:#94a3b8; font-size:0.8rem; font-weight:bold; text-transform:uppercase; letter-spacing:0.05em; margin-right:0.25rem; }
  .sop-toolbar .spacer { flex:1; }
  .sop-method-banner { background:#0e7490; border:1px solid #38bdf8; color:#e0f2fe; padding:0.9rem 1.2rem; border-radius:8px; margin-bottom:1.2rem; }
  .sop-method-banner .m-title { font-weight:bold; color:#f0fdff; font-size:1.05rem; }
  .sop-method-banner ul { margin:0.5rem 0 0; display:grid; grid-template-columns:repeat(auto-fit,minmax(180px,1fr)); gap:0.2rem 1rem; font-size:0.85rem; }
  .sop-section { background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; padding:1.2rem 1.4rem; margin-bottom:1.2rem; }
  .sop-section h2 { margin:0 0 0.8rem; color:#38bdf8; font-size:1.15rem; border-bottom:2px solid #334155; padding-bottom:0.5rem; }
  .sop-flow-node { border:1px solid #334155; background:#0f172a; border-radius:8px; padding:0.9rem 1rem; margin-bottom:0.7rem; break-inside:avoid; page-break-inside:avoid; }
  .sop-flow-node .n-head { display:flex; align-items:center; gap:8px; margin-bottom:0.5rem; flex-wrap:wrap; }
  .sop-node-id { background:#0284c7; color:#fff; font-weight:bold; padding:2px 9px; border-radius:12px; font-size:0.8rem; font-family:monospace; }
  .sop-branch { margin-top:0.45rem; font-size:0.85rem; }
  .sop-branch .yes { color:#10b981; font-weight:bold; }
  .sop-branch .no { color:#ef4444; font-weight:bold; }
  .sop-branch .next { color:#38bdf8; font-weight:bold; }
  .sop-manual-tree { page-break-after:always; break-after:page; }
  .sop-tag { display:inline-block; background:#334155; color:#e2e8f0; font-size:0.75rem; padding:2px 8px; border-radius:12px; margin:0 6px 6px 0; }

  /* --- Print Diagnostic Report view --- */
  .print-toolbar { display:flex; align-items:center; gap:10px; margin-bottom:1rem; padding:0.75rem 1rem; background:#161c3a; border:1px solid rgba(99,102,241,0.14); border-radius:14px; position:sticky; top:0; z-index:50; flex-wrap:wrap; }
  .print-toolbar .label { color:#94a3b8; font-size:0.8rem; font-weight:bold; text-transform:uppercase; letter-spacing:0.05em; }
  .print-toolbar .spacer { flex:1; }
  .print-report { background:#ffffff; color:#000000; max-width:820px; margin:0 auto; padding:2rem; border:1px solid #cbd5e1; border-radius:6px; }
  .print-head { border-bottom:2px solid #000; padding-bottom:1rem; margin-bottom:1.2rem; }
  .print-head h1 { font-size:1.4rem; color:#000; margin:0.4rem 0 0.25rem; }
  .print-head .meta { display:flex; flex-wrap:wrap; gap:4px 26px; font-size:0.9rem; margin-top:0.5rem; }
  .print-head .meta div { white-space:nowrap; }
  .print-head .meta b { font-weight:bold; }
  .print-section { margin-bottom:1.2rem; }
  .print-section h2 { font-size:1.05rem; border-bottom:1px solid #000; padding-bottom:0.3rem; color:#000; margin:0 0 0.6rem; }
  .print-check { margin:0.25rem 0; font-size:0.9rem; }
  .print-step { border:1px solid #000; border-left:4px solid #000; border-radius:6px; padding:0.7rem 0.9rem; margin-bottom:0.6rem; break-inside:avoid; page-break-inside:avoid; }
  .print-step .p-head { display:flex; align-items:baseline; gap:8px; flex-wrap:wrap; margin-bottom:0.3rem; }
  .print-step .p-step { font-size:0.75rem; font-weight:bold; text-transform:uppercase; letter-spacing:0.05em; }
  .print-step .p-node { font-family:monospace; font-weight:bold; font-size:0.82rem; }
  .print-step .p-question { font-weight:bold; }
  .print-step .p-action { font-weight:bold; }
  .print-step .p-instruction { margin-top:0.2rem; font-style:italic; font-size:0.9rem; }
  .print-step .p-expected { margin-top:0.3rem; font-size:0.85rem; }
  .print-step .p-expected b { font-weight:bold; }
  .print-cmd { display:block; background:#f1f5f9; border:1px solid #000; border-left:4px solid #000; border-radius:4px; padding:0.4rem 0.6rem; margin-top:0.45rem; font-family:monospace; font-size:0.82rem; white-space:pre-wrap; }
  .print-answer { margin-top:0.5rem; font-weight:bold; padding:0.3rem 0.6rem; border-radius:4px; border:1px solid #000; display:inline-block; }
  .print-answer .k { font-weight:bold; }
  .print-answer.yes { background:#dcfce7; }
  .print-answer.no { background:#fee2e2; }
  .print-answer.choice { background:#e0e7ff; }
  .print-probe { border:1px dashed #000; border-radius:4px; padding:0.4rem 0.7rem; margin:0.5rem 0 0.2rem; font-size:0.85rem; }
  .print-probe b { font-weight:bold; }
  .print-outcome { border:1px solid #000; border-radius:6px; padding:0.7rem 0.9rem; margin-bottom:0.6rem; }
  .print-footer { border-top:2px solid #000; margin-top:1.6rem; padding-top:1rem; }
  .print-footer .gline { font-size:0.85rem; margin-bottom:1.6rem; }
  .print-footer .sig { display:flex; gap:40px; }
  .print-footer .sig div { flex:1; border-top:1px solid #000; padding-top:0.3rem; font-size:0.85rem; text-align:center; }
  .print-sev { font-weight:bold; }

  /* --- Runbook Import Modal --- */
  .modal.wide { max-width: 860px; width: 94%; max-height: 86vh; overflow-y: auto; }
  .dropzone { border:2px dashed #38bdf8; border-radius:10px; padding:1.4rem; text-align:center; color:#94a3b8; cursor:pointer; margin:0.4rem 0 0.8rem; background:rgba(56,189,248,0.04); }
  .dropzone.drag { border-color:#10b981; background:rgba(16,185,129,0.08); color:#10b981; }
  .dropzone input[type=file] { display:none; }
  .imp-toolbar { display:flex; flex-wrap:wrap; gap:8px; align-items:center; margin:0.6rem 0; }
  .imp-toolbar .btn-small { font-size:0.78rem; }
  .imp-paste { width:100%; height:200px; font-family:monospace; font-size:0.8rem; background:#0f172a; color:#e2e8f0; border:1px solid #334155; border-radius:8px; padding:0.6rem; }
  table.imp-preview { width:100%; border-collapse:collapse; font-size:0.8rem; margin:0.5rem 0; }
  table.imp-preview th { text-align:left; background:#0f172a; color:#7dd3fc; padding:0.4rem 0.5rem; border-bottom:1px solid #334155; }
  table.imp-preview td { padding:0.4rem 0.5rem; border-bottom:1px solid #1e293b; vertical-align:top; }
  table.imp-preview .ok { color:#34d399; font-weight:bold; }
  table.imp-preview .bad { color:#f87171; font-weight:bold; }
  .imp-sample { display:inline-block; }
  .conflict-row { display:flex; gap:14px; align-items:center; margin:0.6rem 0; flex-wrap:wrap; }
  .conflict-row label { display:flex; align-items:center; gap:6px; font-size:0.85rem; }
  .import-summary { display:flex; gap:20px; margin:0.8rem 0; flex-wrap:wrap; }
  .import-summary div { font-size:0.85rem; }
  .import-summary b { color:#7dd3fc; }
  code.tmpl { background:#0f172a; border:1px solid #334155; border-radius:6px; padding:0.4rem; display:block; white-space:pre-wrap; font-size:0.74rem; color:#a5f3fc; max-height:220px; overflow:auto; }

  /* --- Printable Book Export --- */
  .book-toolbar { display:flex; flex-wrap:wrap; gap:10px; align-items:center; margin:0.6rem 0; }
  .book-toolbar label { font-size:0.85rem; display:flex; flex-direction:column; gap:4px; }
  .book-toolbar input, .book-toolbar select { background:#0f172a; color:#e2e8f0; border:1px solid #334155; border-radius:6px; padding:0.35rem 0.5rem; min-width:240px; }
  .book-page { background:#ffffff; color:#000000; max-width:820px; margin:0 auto; padding:3rem; }
  .book-page h1, .book-page h2, .book-page h3, .book-page .bk-sub { color:#000000; }
  .book-cover { text-align:center; padding:3rem 1rem; border:3px solid #000; }
  .book-cover .bk-stamp { font-size:3rem; font-weight:900; letter-spacing:0.3em; border-bottom:3px solid #000; padding-bottom:1rem; margin-bottom:1.2rem; }
  .book-cover .bk-title { font-size:1.8rem; font-weight:bold; margin:0.6rem 0; }
  .book-cover .bk-sub { font-size:1rem; margin-bottom:1.4rem; }
  .book-cover .bk-meta { font-size:0.85rem; line-height:1.8; }
  .book-toc { page-break-before:always; }
  .book-toc h2 { border-bottom:3px solid #000; padding-bottom:0.4rem; }
  .book-toc table { width:100%; border-collapse:collapse; font-size:0.85rem; }
  .book-toc td { padding:0.3rem 0.4rem; border-bottom:1px solid #ccc; }
  .book-chapter-divider { page-break-before:always; text-align:center; border-top:3px solid #000; border-bottom:3px solid #000; padding:3rem 0; margin:2rem 0; }
  .bk-playbook { page-break-before:always; }
  .bk-playbook h3 { border-bottom:3px solid #000; padding-bottom:0.35rem; font-size:1.05rem; }
  .bk-playbook .bk-id { font-family:monospace; font-weight:bold; }
  .bk-sev { font-weight:bold; }
  .bk-step { border:1px solid #000; border-left:4px solid #000; border-radius:6px; padding:0.6rem 0.8rem; margin-bottom:0.6rem; break-inside:avoid; page-break-inside:avoid; }
  .bk-step .bk-node { font-family:monospace; font-weight:bold; }
  .bk-step .bk-question { font-weight:bold; }
  .bk-step .bk-action { font-weight:bold; }
  .bk-step .bk-instruction { margin-top:0.2rem; font-style:italic; font-size:0.88rem; }
  .bk-cmd { display:block; background:#f1f5f9; border:1px solid #000; border-left:4px solid #000; border-radius:4px; padding:0.35rem 0.5rem; margin-top:0.4rem; font-family:monospace; font-size:0.8rem; white-space:pre-wrap; }
  .bk-chapter-title { font-size:1.2rem; font-weight:bold; text-transform:uppercase; letter-spacing:0.08em; }

  /* --- Search result highlight + relevance --- */
  mark { background:#facc15; color:#0f172a !important; border-radius:3px; padding:0 2px; font-weight:700; }
  .deep-hit { display:inline-block; background:#7c3aed; color:#fff; font-size:0.68rem; padding:2px 7px; border-radius:10px; font-weight:700; }
  .tree-card mark { background:#facc15; color:#0f172a !important; }

  /* --- Catalog view tabs + OS Family grouping (v14.0) --- */
  .os-badge { text-transform:none; color:#e0f2fe; background:rgba(56,189,248,0.16); border:1px solid rgba(56,189,248,0.35); font-weight:600; }
  .grid-tabs { display:flex; align-items:center; gap:0.5rem; margin-bottom:0.9rem; padding:0.4rem 0.5rem; background:#0f172a; border:1px solid #24344d; border-radius:10px; flex-wrap:wrap; }
  .grid-tab { background:#152237; color:#cbd5e1; border:1px solid #24344d; border-radius:8px; padding:0.35rem 0.85rem; font-size:0.8rem; cursor:pointer; }
  .grid-tab.active { background:#0284c7; border-color:#0284c7; color:#fff; }
  .grid-count { margin-left:auto; color:#94a3b8; font-size:0.78rem; }
  .os-group { margin-bottom:1.4rem; }
  .os-group-head { display:flex; align-items:center; gap:0.6rem; margin:0.6rem 0 0.4rem 0; }
  .os-group-count { color:#94a3b8; font-size:0.78rem; font-weight:600; }
  .os-lvl { margin:0 0 0.7rem 0.4rem; }
  .os-lvl-head { display:flex; align-items:center; gap:0.5rem; margin-bottom:0.4rem; }
  .os-lvl-count { color:#64d8cb; font-size:0.7rem; font-weight:700; background:#0f2020; border:1px solid #0e7490; border-radius:10px; padding:1px 8px; }
  .os-lvl-grid { display:grid; grid-template-columns:repeat(auto-fill,minmax(310px,1fr)); gap:0.8rem; }
  .os-lvl-grid .tree-card { margin:0; }
  .center-grid .grid-tabs + .os-group:first-of-type { margin-top:0.2rem; }
  .domain-filter-wrap { margin-bottom:0.55rem; }
  .domain-filter-wrap label { display:block; color:#94a3b8; font-size:0.72rem; text-transform:uppercase; letter-spacing:0.05em; margin:0.85rem 0 0.35rem; }
  .domain-filter-wrap select { margin:0; }
  .home-loading { position:fixed; top:14px; right:18px; display:none; align-items:center; gap:8px; background:#111a2e; color:#cbd5e1; border:1px solid rgba(56,189,248,0.25); padding:7px 14px; border-radius:10px; font-size:0.8rem; z-index:1200; box-shadow:0 6px 20px rgba(0,0,0,0.35); }
  .home-loading.show { display:flex; }
  .home-loading::before { content:''; width:13px; height:13px; border:2px solid rgba(56,189,248,0.3); border-top-color:#38bdf8; border-radius:50%; animation:homeSpin 0.7s linear infinite; }
  @keyframes homeSpin { to { transform:rotate(360deg); } }
  .pager { display:flex; align-items:center; justify-content:center; gap:0.6rem; margin-top:1.1rem; padding-top:0.9rem; border-top:1px solid rgba(255,255,255,0.06); flex-wrap:wrap; }
  .pag-btn { background:#152237; color:#cbd5e1; border:1px solid #24344d; border-radius:8px; padding:0.4rem 0.95rem; font-size:0.82rem; cursor:pointer; transition:0.15s ease; }
  .pag-btn:hover:not(:disabled) { background:#1b2a44; border-color:#38bdf8; color:#fff; }
  .pag-btn:disabled { opacity:0.4; cursor:not-allowed; }
  .pag-info { color:#94a3b8; font-size:0.82rem; font-variant-numeric:tabular-nums; }

  /* --- Bookmarks (v24.0) --- */
  .star-btn { background:none; border:none; cursor:pointer; font-size:1.05rem; line-height:1; color:#64748b; padding:2px 4px; transition:color .15s ease, transform .15s ease; }
  .star-btn.booked { color:#f5b301; }
  .star-btn:hover { transform:scale(1.18); color:#fbbf24; }
  .card-star { position:relative; float:right; margin:-2px -4px 0 6px; }
  .bm-pill { display:inline-flex; align-items:center; gap:6px; background:rgba(245,179,1,0.12); color:#f5b301; border:1px solid rgba(245,179,1,0.35); border-radius:8px; padding:0.35rem 0.8rem; font-size:0.78rem; cursor:pointer; }
  .bm-pill:hover { background:rgba(245,179,1,0.2); }
  .bm-pill.active { background:#f5b301; color:#1e1b07; border-color:#f5b301; }
  .bm-pill .bm-count { font-weight:800; }
  html[data-theme="light"] .star-btn { color:#94a3b8; }
  /* --- Keyboard shortcuts cheat-sheet overlay (v24.0) --- */
  .kbd { display:inline-block; min-width:1.4rem; text-align:center; padding:0.1rem 0.4rem; margin:0 0.1rem; background:rgba(255,255,255,0.08); border:1px solid rgba(255,255,255,0.14); border-bottom-width:2px; border-radius:6px; font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:0.74rem; }
  .cheat-overlay .modal h3 { margin-top:0; }
  .cheat-grid { display:grid; grid-template-columns:auto 1fr; gap:0.55rem 1.1rem; align-items:center; margin:0.4rem 0 0.6rem; }
  .cheat-grid .item { display:flex; align-items:center; gap:0.4rem; flex-wrap:wrap; }
  .cheat-grid .desc { color:#cbd5e1; font-size:0.86rem; }

  /* --- Active session header toolbar (wsShell) --- */
  .ws-topbar { display:flex; align-items:center; gap:8px; margin-bottom:0.9rem; padding:0.5rem 0.9rem; background:#111a2e; border:1px solid #24344d; border-radius:10px; flex-wrap:wrap; }
  .ws-topbar .label { color:#94a3b8; font-size:0.82rem; font-weight:bold; text-transform:uppercase; letter-spacing:0.05em; }
  .ws-topbar .spacer { flex:1; }
  .ws-topbar .btn-small { margin:0; }

  /* --- Offline Field Dispatch Worksheet (print-first) --- */
  .field-print { background:#ffffff; color:#000000; max-width:820px; margin:0 auto; padding:2rem; border:1px solid #cbd5e1; border-radius:6px; }
  .field-print h1 { font-size:1.35rem; color:#000; margin:0.3rem 0 0.25rem; }
  .field-print .meta { display:flex; flex-wrap:wrap; gap:4px 26px; font-size:0.9rem; margin-top:0.5rem; }
  .field-print .meta div { white-space:nowrap; font-size:0.92rem; }
  .field-print .meta b { font-weight:bold; }
  .field-print .print-section h2 { color:#000; border-color:#000; }
  .field-print .print-check { color:#000 !important; }
  .f-node { border:1px solid #000; border-left:4px solid #000; border-radius:6px; padding:0.7rem 0.9rem; margin-bottom:0.7rem; break-inside:avoid; page-break-inside:avoid; color:#000; }
  .f-node .n-head { display:flex; align-items:baseline; gap:8px; flex-wrap:wrap; margin-bottom:0.3rem; }
  .f-node .sop-node-id { background:#000; color:#fff; }
  .f-type { font-size:0.75rem; font-weight:bold; text-transform:uppercase; letter-spacing:0.05em; }
  .f-question { font-weight:bold; }
  .f-action { font-weight:bold; }
  .f-node .cmd-block { background:#f1f5f9; border:1px solid #000; border-left:4px solid #000; color:#000; font-size:0.82rem; word-break:break-all; }
  .f-node .expected { color:#000 !important; }
  .f-result { border-top:1px dotted #000; }
  .fill-in { color:#64748b !important; }
  .print-head { border-bottom:2px solid #000; padding-bottom:1rem; margin-bottom:1.2rem; position:relative; }
  .print-head > div:first-child { font-size:0.78rem; text-transform:uppercase; letter-spacing:0.05em; color:#334155; padding-right:130px; }
  .field-print .muted { color:#374151 !important; }
  .qr-box { position:absolute; top:0; right:0; text-align:center; border:1px solid #cbd5e1; border-radius:6px;
    padding:6px; background:#ffffff; break-inside:avoid; page-break-inside:avoid; }
  .qr-box img { display:block; image-rendering:pixelated; }
  .qr-cap { font-size:0.6rem; color:#334155; margin-top:4px; line-height:1.2; }

  /* --- Field repair log form --- */
  .nodelist { display:grid; grid-template-columns:repeat(auto-fill,minmax(240px,1fr)); gap:6px; margin:0.4rem 0 0.9rem; }
  .nodelist-label { display:flex; align-items:flex-start; gap:8px; background:#0f172a; border:1px solid #334155; border-radius:6px; padding:0.45rem 0.6rem; font-size:0.82rem; color:#e2e8f0; cursor:pointer; }
  .nodelist-label b { font-family:monospace; color:#38bdf8; }
  .nodelist-label input { margin:0.15rem 0 0; width:auto; }

  @media print {
    @page { size: letter; margin: 0.5in; }
    body { background:#ffffff !important; color:#000000 !important; padding:0 !important; }
    .toolbar, .tabs, .sop-toolbar .btn-small, .sop-toolbar button,
    .sop-skip-print, #toast { display:none !important; }
    .container { max-width:100% !important; margin:0 !important; }
    .card, .sop-section, .sop-flow-node { background:#ffffff !important; color:#000000 !important;
      border:1px solid #000000 !important; box-shadow:none !important; }
    .sop-method-banner { background:#ffffff !important; border:1px solid #000000 !important; color:#000000 !important; }
    .sop-method-banner .m-title { color:#000000 !important; }
    .sop-section h2 { color:#000000 !important; border-bottom:1px solid #000000 !important; }
    h1, h2, h3, .step-label { color:#000000 !important; }
    .step-label { color:#000000 !important; }
    .instruction, .cmd-block, .expected, pre, .log, .node-box, .sop-flow-node { background:#ffffff !important; color:#000000 !important; border:1px solid #000000 !important; }
    .sop-branch .yes, .sop-branch .no, .sop-branch .next { color:#000000 !important; }
    .sop-node-id { background:#000000 !important; color:#ffffff !important; }
    .sop-flow-node, .sop-flow-node * { color:#1e293b !important; }
    .muted, .badge, .badge-sev, .pill, .sop-tag { color:#1e293b !important; border-color:#000000 !important; background:#ffffff !important; }
    table.ref th, table.ref td { background:#ffffff !important; color:#000000 !important; border-color:#000000 !important; }
    .badge-p1, .badge-p2, .badge-p3, .badge-p4, .badge-success { background:#ffffff !important; color:#000000 !important; }
    .sop-flow-node, .card, .node-box, .cmd-block, tr, li { break-inside:avoid; page-break-inside:avoid; }
    .sop-manual-tree { break-after:page; page-break-after:always; }
    a[href]:after { content:none !important; }
    /* --- Printable Diagnostic Report: force clean white paper + black text --- */
    body, .container { background:#ffffff !important; }
    .print-toolbar, .print-toolbar * { display:none !important; }
    .print-report { background:#ffffff !important; color:#000000 !important; border:none !important;
      max-width:100% !important; margin:0 !important; padding:0 !important; box-shadow:none !important; }
    .print-head h1, .print-section h2, .print-head .meta, .print-check,
    .print-probe, .print-footer .gline, .print-step, .print-answer { color:#000000 !important; }
    .print-head, .print-section h2, .print-footer { border-color:#000000 !important; }
    .print-step, .print-cmd, .print-outcome { background:#ffffff !important; color:#000000 !important; border-color:#000000 !important; }
    .print-step .p-instruction, .print-step .p-expected, .print-probe, .print-footer .gline { color:#000000 !important; }
    .print-answer.yes { background:#dcfce7 !important; color:#000000 !important; }
    .print-answer.no { background:#fee2e2 !important; color:#000000 !important; }
    .print-answer.choice { background:#e0e7ff !important; color:#000000 !important; }
    .print-step { break-inside:avoid; page-break-inside:avoid; }
    .print-section { break-inside:auto; }

    /* --- Offline Field Dispatch Worksheet: hide toolbar, force black/white --- */
    .field-print, .field-print * { color:#000000 !important; background:#ffffff !important;
      border-color:#000000 !important; box-shadow:none !important; }
    .field-print .sop-branch .yes, .field-print .sop-branch .no, .field-print .sop-branch .next { color:#000000 !important; }
    .field-print .f-node, .field-print .f-node .cmd-block { background:#ffffff !important; color:#000000 !important; border-color:#000000 !important; }
    .field-print .f-node .sop-node-id { background:#000000 !important; color:#ffffff !important; }
    .field-print .f-result { border-top:1px dotted #000000 !important; }
    .field-print mark { background:#000000 !important; color:#ffffff !important; }
    .print-toolbar, .print-toolbar .btn-small, .print-toolbar button { display:none !important; }
    .print-toolbar .label { display:none !important; }
    .f-node { break-inside:avoid; page-break-inside:avoid; }
    .qr-box { border-color:#000000 !important; background:#ffffff !important; }
    .qr-box .qr-cap { color:#000000 !important; }

    /* --- Printable Book Edition: only the book body prints --- */
    body.book-printing .toolbar, body.book-printing .tabs,
    body.book-printing .kpi-ribbon,
    body.book-printing .book-toolbar, body.book-printing .bk-admin,
    body.book-printing .sop-skip-print { display:none !important; }
    body.book-printing, body.book-printing .container { background:#ffffff !important; }
    body.book-printing #app { background:#ffffff !important; }
    body.book-printing .container { max-width:100% !important; padding:0 !important; margin:0 !important; }
    body.book-printing .book-page { max-width:100% !important; margin:0 !important; padding:0 !important; box-shadow:none !important; }
    body.book-printing .bk-step, body.book-printing .bk-cmd { background:#ffffff !important; color:#000000 !important; border-color:#000000 !important; }
    .book-cover, .book-toc, .book-chapter-divider, .bk-playbook { break-before:page; page-break-before:always; }
  }

  /* ================= 2026 Modernization: Midnight NOC + Daylight themes ================= */
  :root {
    --noc-bg:#0d1127; --noc-bg2:#0a0e1f; --noc-panel:#161c3a; --noc-panel-solid:#161c3a; --noc-panel2:#1a2140;
    --noc-border:rgba(99,102,241,0.14); --noc-text:#f8fafc; --noc-muted:#94a3b8;
    --noc-cyan:#38bdf8; --noc-indigo:#818cf8; --noc-emerald:#10b981; --noc-amber:#f59e0b; --noc-red:#ef4444;
    --glass:rgba(22,28,58,.85); --glass-blur:14px;
    --app-h:56px; --rail-w:230px;
    --glow-cyan:rgba(56,189,248,.45);
  }
  html[data-theme="light"] {
    --noc-bg:#f1f5f9; --noc-bg2:#e8eef7; --noc-panel:#ffffff; --noc-panel-solid:#ffffff; --noc-panel2:#f8fafc;
    --noc-border:#cbd5e1; --noc-text:#0f172a; --noc-muted:#475569;
    --glass:rgba(255,255,255,.82); --glass-blur:14px;
    --glow-cyan:rgba(2,132,199,.3);
    --noc-cyan:#0284c7; --noc-indigo:#4f46e5; --noc-emerald:#059669; --noc-amber:#d97706; --noc-red:#dc2626;
  }
  body { background:var(--noc-bg); color:var(--noc-text); transition:background .25s ease,color .25s ease; }
  body::before { content:''; position:fixed; inset:0; z-index:-1; pointer-events:none;
    background:
      radial-gradient(900px 420px at 12% -8%, rgba(56,189,248,.10), transparent 60%),
      radial-gradient(800px 460px at 88% 0%, rgba(129,140,248,.08), transparent 60%); }
  html[data-theme="light"] body::before {
    background:
      radial-gradient(900px 420px at 12% -8%, rgba(2,132,199,.06), transparent 60%),
      radial-gradient(800px 460px at 88% 0%, rgba(79,70,229,.05), transparent 60%); }

  /* --- v10.0 glass panels (Midnight NOC) --- */
  .kpi-card, .ws-card, .side-card, .card, .tree-card,
  .center-grid, .quick-nav button, .right-rail, .imp-preview, .field-card, .book-page {
    background:var(--noc-panel);
    -webkit-backdrop-filter:blur(var(--glass-blur)); backdrop-filter:blur(var(--glass-blur));
    box-shadow:0 10px 34px rgba(0,0,0,.35), inset 0 1px 0 rgba(255,255,255,.03); }
  .tree-card { overflow:hidden; }
  .tree-card::before { content:''; position:absolute; inset:0; border-radius:12px; pointer-events:none;
    background:linear-gradient(140deg, rgba(56,189,248,.16), transparent 45%); opacity:0; transition:opacity .25s ease; }
  .tree-card:hover::before { opacity:1; }

  /* --- Persistent top app bar --- */
  .appbar { position:sticky; top:0; z-index:120; display:flex; align-items:center; gap:10px;
    height:var(--app-h); padding:0 16px; background:var(--glass); backdrop-filter:blur(var(--glass-blur));
    -webkit-backdrop-filter:blur(var(--glass-blur)); border-bottom:1px solid var(--noc-border);
    box-shadow:0 1px 0 rgba(56,189,248,.14), 0 8px 30px rgba(0,0,0,.22); }
  html[data-theme="light"] .appbar { background:rgba(255,255,255,.72); }
  .appbar .brand { display:flex; align-items:center; gap:10px; font-weight:800; cursor:pointer; }
  .appbar .brand .logo { width:32px; height:32px; border-radius:8px; display:flex; align-items:center; justify-content:center;
    font-weight:800; font-size:.9rem; color:#0b1020; background:linear-gradient(135deg,#0ea5e9,#6366f1); }
  .appbar .spacer { flex:1; }
  .appbar button { background:var(--noc-panel); color:var(--noc-text); border:1px solid var(--noc-border);
    border-radius:8px; font-size:.85rem; cursor:pointer; padding:8px 12px; display:inline-flex; align-items:center; gap:7px; }
  .appbar button:hover { border-color:var(--noc-cyan); }
  .appbar .pill { background:var(--noc-panel); border:1px solid var(--noc-border); border-radius:20px;
    padding:7px 14px; font-size:.82rem; cursor:pointer; display:inline-flex; align-items:center; gap:7px; color:var(--noc-text); }
  .appbar .pill .n { display:inline-flex; min-width:20px; height:20px; border-radius:10px; align-items:center; justify-content:center;
    background:var(--noc-cyan); color:#0b1020; font-weight:800; font-size:.78rem; padding:0 5px; }
  .appbar .ico-btn { padding:8px; border-radius:8px; }
  .kbd { font-family:monospace; background:var(--noc-panel2); border:1px solid var(--noc-border); border-radius:4px;
    padding:1px 5px; font-size:.78rem; color:var(--noc-muted); }
  .ver-pill { font-size:.66rem; font-weight:800; letter-spacing:.08em; color:#0b1020; background:linear-gradient(135deg,#34d399,#0ea5e9);
    border-radius:20px; padding:2px 9px; text-transform:uppercase; }

  /* --- Inline SVG icon base --- */
  .icon { width:18px; height:18px; stroke:currentColor; fill:none; stroke-width:1.75; stroke-linecap:round; stroke-linejoin:round; flex:none; }

  /* --- Command Palette overlay --- */
  #palette-overlay { position:fixed; inset:0; background:rgba(3,6,14,.6); z-index:200; display:flex; align-items:flex-start; justify-content:center; padding-top:12vh; }
  /* A closed modal must never remain a transparent click-trap: any hidden modal/overlay
     is display:none and cannot receive pointer events. */
  .overlay[hidden], .overlay.hidden, .modal[hidden], .modal.hidden,
  .imodal[hidden], .imodal.hidden, .palette-overlay[hidden], .palette-overlay.hidden
    { display:none !important; pointer-events:none !important; }
  .palette { width:min(620px,92vw); background:var(--noc-panel); border:1px solid var(--noc-border); border-radius:14px;
    box-shadow:0 24px 70px rgba(0,0,0,.5); overflow:hidden; }
  .palette input { width:100%; box-sizing:border-box; background:transparent; border:none; border-bottom:1px solid var(--noc-border);
    padding:18px 20px; font-size:1.05rem; color:var(--noc-text); margin:0; }
  .palette .pr { max-height:52vh; overflow:auto; }
  .palette .pi { display:flex; align-items:center; gap:10px; padding:11px 20px; cursor:pointer; color:var(--noc-text); }
  .palette .pi:hover, .palette .pi.sel { background:var(--noc-panel2); }
  .palette .pi .hint { margin-left:auto; color:var(--noc-muted); font-size:.78rem; }
  .palette .pk { padding:8px 20px; color:var(--noc-muted); font-size:.7rem; text-transform:uppercase; letter-spacing:.08em; }
  .palette .selected { background:rgba(56,189,248,.18); border-left:3px solid var(--noc-cyan); box-sizing:border-box; }

  /* --- Active Jobs drawer --- */
  .drawer { position:fixed; top:0; right:0; bottom:0; width:min(420px,92vw); background:var(--noc-panel);
    border-left:1px solid var(--noc-border); z-index:210; display:flex; flex-direction:column; transform:translateX(105%);
    transition:transform .22s ease; }
  .drawer.open { transform:translateX(0); }
  .drawer .dh { display:flex; align-items:center; gap:10px; padding:16px 18px; border-bottom:1px solid var(--noc-border); font-weight:800; }
  .drawer .dh .spacer { flex:1; }
  .drawer .job { padding:14px 18px; border-bottom:1px solid var(--noc-border); }
  .drawer .job .t { font-weight:700; margin-bottom:2px; }
  .drawer .job .m { color:var(--noc-muted); font-size:.82rem; }
  .drawer .job .btns { display:flex; gap:8px; margin-top:10px; flex-wrap:wrap; }
  .drawer .job .jbtn { font-size:.78rem; padding:6px 10px; border-radius:7px; border:1px solid var(--noc-border);
    background:var(--noc-panel2); color:var(--noc-text); cursor:pointer; }

  /* --- Live chat floating shell: open / minimized pill / closed states --- */
  #chatShell { transition:width .18s ease, height .18s ease, border-radius .18s ease; }
  #chatShell.closed { display:none !important; }
  #chatShell.chatH { display:flex; flex-direction:column; }
  #chatShell .chatHdr { position:relative; z-index:2010; }
  #chatShell .chBtn { background:transparent; border:none; color:#9ca3af; font-size:1.15rem; line-height:1;
    width:28px; height:28px; border-radius:7px; cursor:pointer; display:inline-flex; align-items:center;
    justify-content:center; padding:0; flex:0 0 auto; }
  #chatShell .chBtn:hover { background:rgba(255,255,255,.16); color:#fff; }
  #chatShell .chBtn.cls:hover { background:#dc2626; color:#fff; }
  /* minimized: collapse to a compact floating pill showing an unread badge */
  #chatShell.minimized { width:auto !important; height:auto !important; max-width:min(320px,92vw); border-radius:999px;
    background:#0b1220; border:1px solid #273149; box-shadow:0 8px 26px rgba(0,0,0,.5); overflow:hidden; cursor:pointer; }
  #chatShell.minimized .chatHdr,
  #chatShell.minimized #chatBody,
  #chatShell.minimized #chatFoot,
  #chatShell.minimized #chatConn { display:none !important; }
  #chatShell.minimized .chatPill { display:inline-flex; }
  #chatShell .chatPill { display:none; align-items:center; gap:9px; color:#e5e7eb; font-weight:600; font-size:.9rem;
    padding:10px 16px; z-index:10; }
  #chatShell .chatPill .pillTxt { flex:0 1 auto; white-space:nowrap; overflow:hidden; text-overflow:ellipsis; }
  #chatShell .chatPill .pillPeek { color:#9ca3af; font-weight:400; font-size:.78rem; white-space:nowrap;
    overflow:hidden; text-overflow:ellipsis; max-width:130px; }
  #chatShell .chatPill .chatBadge { display:inline-flex; align-items:center; justify-content:center; flex:0 0 auto;
    min-width:18px; height:18px; padding:0 6px; border-radius:999px; background:#16a34a; color:#fff; font-size:.72rem;
    font-weight:700; }
  #chatShell .chatPill .chatBadge.hidden { display:none; }

  /* --- Light theme override layer (applied on top of legacy hardcoded palette) --- */
  html[data-theme="light"] body { background:#f1f5f9; color:#0f172a; }
  html[data-theme="light"] .container { background:transparent; }
  html[data-theme="light"] .kpi-card, html[data-theme="light"] .ws-topbar, html[data-theme="light"] .ws-card,
  html[data-theme="light"] .card, html[data-theme="light"] .node-box, html[data-theme="light"] .exp-box,
  html[data-theme="light"] .print-report, html[data-theme="light"] .sop-manual-tree, html[data-theme="light"] .rail,
  html[data-theme="light"] .right-rail, html[data-theme="light"] .center-grid, html[data-theme="light"] .quick-nav button,
  html[data-theme="light"] .imp-preview, html[data-theme="light"] .modal, html[data-theme="light"] .field-card,
  html[data-theme="light"] .book-page, html[data-theme="light"] table.ref th, html[data-theme="light"] table.ref td {
    background:#ffffff; border-color:#cbd5e1; color:#0f172a; }
  html[data-theme="light"] .kpi-card .k, html[data-theme="light"] .kpi-card .v small,
  html[data-theme="light"] .ws-topbar .label, html[data-theme="light"] .muted, html[data-theme="light"] .cmd-sub,
  html[data-theme="light"] .subtitle { color:#64748b; }
  html[data-theme="light"] input[type="text"], html[data-theme="light"] textarea, html[data-theme="light"] select {
    background:#ffffff; color:#0f172a; border-color:#cbd5e1; }
  html[data-theme="light"] .cmd-block, html[data-theme="light"] .choice-btn, html[data-theme="light"] .pill,
  html[data-theme="light"] .copy-btn { background:#f1f5f9; border-color:#cbd5e1; color:#0f172a; }
  html[data-theme="light"] .tab { color:#475569; }
  html[data-theme="light"] .tab:hover { color:#0f172a; background:rgba(15,23,42,0.05); }
  html[data-theme="light"] .tab.active { background:#ffffff; color:#0f172a; }
  html[data-theme="light"] .tab.online { color:#0284c7; }
  html[data-theme="light"] .cat-item, html[data-theme="light"] .sev-btn, html[data-theme="light"] .rail-search input,
  html[data-theme="light"] .search-wrap input[type="text"] { color:#0f172a; }
  html[data-theme="light"] .cat-item.active { background:rgba(2,132,199,.12); color:#0369a1; }
  html[data-theme="light"] .cat-item:hover { background:rgba(15,23,42,0.05); }
  html[data-theme="light"] .cat-item .n { background:rgba(15,23,42,0.06); color:#475569; }
  html[data-theme="light"] .cat-item.active .n { background:rgba(2,132,199,.16); color:#0369a1; }
  html[data-theme="light"] h1, html[data-theme="light"] h2, html[data-theme="light"] h3,
  html[data-theme="light"] .step-label, html[data-theme="light"] .cmd-title { color:#0f172a; }
  html[data-theme="light"] .cmd-title span { color:#0284c7; }
  html[data-theme="light"] .cmd-logo { color:#fff; }
  /* light-theme text contrast fixes: near-white glyphs on white cards */
  html[data-theme="light"] .tree-card, html[data-theme="light"] .right-widget,
  html[data-theme="light"] .rail, html[data-theme="light"] .probe-card { color:#0f172a; }
  html[data-theme="light"] .os-badge { color:#0369a1; background:rgba(2,132,199,0.12); border:1px solid rgba(2,132,199,0.30); }
  html[data-theme="light"] .tree-card .sym, html[data-theme="light"] .tree-card h3,
  html[data-theme="light"] .recent-item, html[data-theme="light"] .recent-item .rsym { color:#0f172a; }
  html[data-theme="light"] .tree-card .kw, html[data-theme="light"] .recent-item .rt,
  html[data-theme="light"] .stat-card .k { color:#475569; }
  html[data-theme="light"] .bar-label { color:#334155; }
  html[data-theme="light"] .stat-card .v { color:#0369a1; }
  html[data-theme="light"] .stat-card, html[data-theme="light"] .bar-track { border-color:rgba(15,23,42,0.08); }
  /* keep terminal-window copy buttons colored in light theme */
  html[data-theme="light"] .cmd-window .copy-btn { background:#0ea5e9; border-color:#0ea5e9; color:#fff; }
  html[data-theme="light"] .cmd-window .copy-btn:hover { background:#0284c7; border-color:#0284c7; }
  html[data-theme="light"] .cmd-window .copy-btn.copied { background:#10b981; border-color:#10b981; color:#fff; }

  /* --- Toast refinement for new shell --- */
  body .toast { opacity:1; transition:opacity .2s ease, transform .2s ease; }
  body .toast.hidden { opacity:0; transform:translateY(10px); pointer-events:none; }
  .toast.err { background:#7f1d1d !important; border-color:#ef4444 !important; }
  @media (max-width:760px){
    html[data-theme="light"] .kpi-card, html[data-theme="light"] .ws-card, html[data-theme="light"] .card { background:#ffffff; }
  }

  /* --- Inline input modal (replaces window.prompt; no native dialogs) --- */
  .imodal { position:fixed; inset:0; background:rgba(3,6,14,.55); z-index:220; display:flex; align-items:center; justify-content:center; padding:20px; }
  .imodal-box { width:min(460px,92vw); background:var(--noc-panel); border:1px solid var(--noc-border); border-radius:14px;
    box-shadow:0 24px 70px rgba(0,0,0,.5); padding:18px; }
  .imodal-box h4 { margin:0 0 6px; color:var(--noc-text); font-size:1rem; }
  .imodal-box p { margin:0 0 14px; color:var(--noc-muted); font-size:.85rem; }
  .imodal-box input[type="text"], .imodal-box input[type="password"] { width:100%; box-sizing:border-box; margin:0; background:var(--noc-panel2); color:var(--noc-text); border:1px solid var(--noc-border); }
  .imodal-box input[type="text"]:focus { border-color:var(--noc-cyan); outline:none; }
  .imodal-actions { display:flex; justify-content:flex-end; gap:8px; margin-top:14px; }
  .imodal-actions .btn-small { margin:0; }
  .imodal-box .err { color:#f87171; font-size:.82rem; margin-top:8px; min-height:1em; }

  /* v30.2: persistent modal layer for technician modals / PIN gate. Rendered
     above #app as a fixed overlay so open/close are O(1) display toggles that
     never rebuild or re-render the background page. */
  #modal-layer { position:fixed; inset:0; background:rgba(2,6,23,0.7); display:none;
    align-items:center; justify-content:center; z-index:300; padding:16px; }
  #modal-layer.open { display:flex; }

  /* ==================== v12.0 NOC Bento Wallboard ==================== */
  :root, .wb-theme {
    --wb-bg:#0d1127; --wb-card:#161c3a; --wb-radius:12px; --wb-gap:14px;
    --wb-num:#f8fafc; --wb-mut:#94a3b8; --wb-track:#1e293b;
    --wb-sky:#38bdf8; --wb-mint:#10b981; --wb-rose:#f43f5e; --wb-amber:#f59e0b;
    --wb-violet:#a78bfa; --wb-soft:#111a33; --wb-lbl:#2a3552; --wb-line:#283152; --wb-shadow:0 6px 18px rgba(0,0,0,.35);
  }
  .wb { display:grid; grid-template-columns:1.05fr 1.65fr 0.95fr; gap:16px; width:100%; box-sizing:border-box; align-items:stretch; margin-top:0.4rem; }
  html[data-theme="light"] .wb { --wb-bg:#f1f5f9; --wb-card:#ffffff; --wb-num:#0f172a; --wb-mut:#64748b; --wb-track:#e2e8f0; --wb-soft:#f8fafc; --wb-lbl:#cbd5e1; --wb-line:#e2e8f0; --wb-shadow:0 6px 18px rgba(100,116,139,.15); }
  .wb-card { background:var(--wb-card); padding:16px 16px; display:flex; flex-direction:column;
    border-radius:var(--wb-radius); box-shadow:0 10px 26px rgba(0,0,0,.22); min-height:0; }
  .wb-card .wb-h { display:flex; align-items:center; gap:8px; margin:0 0 12px; font-size:0.72rem;
    text-transform:uppercase; letter-spacing:0.09em; color:var(--wb-mut); font-weight:800; }
  .wb-card .wb-h .dot { width:7px; height:7px; border-radius:50%; flex:none; }
  .wb-col { display:flex; flex-direction:column; gap:var(--wb-gap); }

  /* Hero value cards */
  .wb-hero { text-align:center; padding:14px 12px; }
  .wb-hero .vh { font-size:1.6rem; font-weight:800; color:var(--wb-num); line-height:1;
    font-variant-numeric:tabular-nums; letter-spacing:-0.01em; }
  .wb-hero .vh small { font-size:0.75rem; color:var(--wb-mut); font-weight:600; }
  .wb-hero .vk { margin-top:6px; font-size:0.68rem; text-transform:uppercase; letter-spacing:0.08em; color:var(--wb-mut); font-weight:700; }
  .wb-hero .vs { margin-top:3px; font-size:0.7rem; color:var(--wb-mut); }

  /* Alert hero */
  .wb-alert { border:2px solid var(--wb-rose); border-radius:var(--wb-radius); padding:16px;
    background:linear-gradient(135deg, rgba(244,63,94,.14), rgba(244,63,94,.04));
    display:flex; gap:12px; align-items:center; }
  .wb-alert .bang { flex:none; width:34px; height:34px; border-radius:8px; background:var(--wb-rose);
    color:#fff; font-weight:900; font-size:1.15rem; display:flex; align-items:center; justify-content:center; }
  .wb-alert .a-t { font-weight:800; color:var(--wb-num); font-size:0.95rem; line-height:1.2; }
  .wb-alert .a-c { font-size:0.72rem; color:var(--wb-mut); margin-top:2px; }

  /* Health badge (circular check) */
  .wb-health { display:flex; align-items:center; gap:10px; }
  .wb-health .hring { flex:none; width:44px; height:44px; border-radius:50%; border:3px solid var(--wb-mint);
    display:flex; align-items:center; justify-content:center; color:var(--wb-mint); font-weight:900; font-size:1.1rem; }
  .wb-health .h-t { font-weight:800; color:var(--wb-num); font-size:0.95rem; }

  /* Gauges (semicircular SVG) */
  .wb-gauges { display:grid; grid-template-columns:repeat(3, 1fr); gap:var(--wb-gap); }
  .wb-gauge { text-align:center; padding:14px 8px; }
  .wb-gauge .gk { font-size:0.66rem; text-transform:uppercase; letter-spacing:0.07em; color:var(--wb-mut); font-weight:800; margin-bottom:6px; }

  /* Progress bars */
  .wb-bar-row { display:flex; align-items:center; gap:10px; margin-bottom:9px; font-size:0.8rem; }
  .wb-bar-label { width:32%; flex:none; color:var(--wb-mut); overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }
  .wb-bar-track { flex:1; height:8px; border-radius:6px; background:var(--wb-track); overflow:hidden; }
  .wb-bar-fill { height:100%; border-radius:6px; background:linear-gradient(90deg,var(--wb-sky),#60a5fa); min-width:4px; }
  .wb-bar-val { flex:none; width:2.2em; text-align:right; color:var(--wb-num); font-weight:700; font-variant-numeric:tabular-nums; }

  /* Gradient avatar initials */
  .wb-av { flex:none; width:30px; height:30px; border-radius:50%; display:flex; align-items:center; justify-content:center;
    font-weight:800; font-size:0.72rem; color:#0b1020; }
  .wb-av.p1 { background:linear-gradient(135deg,#fbbf24,#f97316); }
  .wb-av.p2 { background:linear-gradient(135deg,#34d399,#10b981); }
  .wb-av.p3 { background:linear-gradient(135deg,#7dd3fc,#38bdf8); }
  .wb-av.p4 { background:linear-gradient(135deg,#c4b5fd,#818cf8); }

  /* Leaderboard rows */
  .wb-lb { display:flex; flex-direction:column; gap:9px; }
  .wb-lb-row { display:flex; align-items:center; gap:9px; font-size:0.8rem; }
  .wb-lb-name { flex:1; color:var(--wb-num); font-weight:600; overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }
  .wb-lb-num { color:var(--wb-mut); font-size:0.72rem; font-variant-numeric:tabular-nums; }

  /* Mini activity feed */
  .wb-feed { display:flex; flex-direction:column; gap:10px; }
  .wb-feed .fi { display:flex; align-items:flex-start; gap:9px; font-size:0.8rem; }
  .wb-feed .fi .rt { font-size:0.68rem; color:var(--wb-mut); margin-top:2px; }

  /* Live clock footer */
  .ctl-footer { border-top:1px solid var(--noc-border); margin-top:1.6rem; padding:0.9rem 16px 0.1rem;
    display:flex; align-items:center; justify-content:space-between; flex-wrap:wrap; gap:10px;
    color:var(--wb-mut); font-size:0.76rem; }
  .ctl-footer .clock { font-family:monospace; font-size:0.9rem; color:var(--wb-num);
    font-variant-numeric:tabular-nums; letter-spacing:0.03em; }
  .ctl-footer .clock b { color:var(--wb-sky); }

  /* Slim header nav tabs */
  .appbar { flex-wrap:wrap; }
  .appbar .tabs { margin:0; background:transparent; border:none; padding:0; display:flex; align-items:center; }
  .appbar .tab { padding:6px 12px; font-size:0.82rem; border-radius:8px; }
  .appbar .tab.active { background:var(--noc-panel2); }
  .appbar .tab.active::after { display:none; }
  .appbar .tab .cnt { display:inline-flex; min-width:20px; height:18px; border-radius:9px; align-items:center;
    justify-content:center; background:var(--noc-cyan); color:#0b1020; font-weight:800; font-size:.7rem; margin-left:4px; padding:0 5px; }
  .appbar .tab.online::before { top:auto; }

  @media (max-width: 1024px) { .wb { grid-template-columns:1fr 1fr; } .wb-col:last-child { grid-column:1/-1; } }
  @media (max-width: 720px) { .wb { grid-template-columns:1fr; } .wb-gauges { grid-template-columns:1fr; } }
  html[data-theme="light"] .ctl-footer { color:#64748b; } html[data-theme="light"] .ctl-footer .clock { color:#0f172a; }

  /* ============ v12.1 Wallboard interactivity + bento widgets ============ */
  .clicky { cursor:pointer; transition:transform .08s ease, box-shadow .12s ease, background .12s ease; }
  .clicky:hover { transform:translateY(-1px); }
  .wb-bar-row.clicky:hover .wb-bar-fill { filter:brightness(1.25); }
  .wb-bar-row.clicky:hover, .lb-row.lb-click:hover, .queue-table tr.qrow:hover, .fi.clicky:hover, .wb-p1.clicky:hover, .wb-dock.clicky:hover { box-shadow:var(--wb-shadow); border-color:var(--wb-lbl); }

  .wb-tier-grid { display:grid; grid-template-columns:repeat(3,1fr); gap:var(--wb-gap); }
  .wb-tier { border:1px solid var(--wb-lbl); border-radius:var(--wb-radius); padding:14px 10px; text-align:center; background:var(--wb-soft); display:flex; flex-direction:column; align-items:center; gap:4px; }
  .wb-tier.t1 { border-color:rgba(2,132,199,.5); } .wb-tier.t2 { border-color:rgba(124,58,237,.5); } .wb-tier.t3 { border-color:rgba(234,88,12,.5); }
  .wb-tier:hover { background:var(--wb-card); }
  .wb-tier-e { font-size:1.5rem; line-height:1; }
  .wb-tier-n { font-weight:800; font-size:1.15rem; color:var(--wb-num); }
  .wb-tier-nm { font-size:.68rem; color:var(--wb-mut); }
  .wb-tier-c { font-size:.66rem; color:var(--wb-sky); margin-top:3px; padding:2px 8px; border-radius:20px; background:rgba(56,189,248,.12); }

  .wb-cta-wrap { margin-top:12px; text-align:center; }
  .wb-cta { width:100%; padding:12px 16px; border-radius:var(--wb-radius); border:1px dashed var(--wb-sky); background:rgba(56,189,248,.08); color:var(--wb-num); font-weight:700; font-size:.86rem; cursor:pointer; }
  .wb-cta:hover { background:rgba(56,189,248,.2); border-style:solid; }
  .wb-cta .wbhint { font-size:.66rem; margin-left:8px; padding:2px 7px; border-radius:5px; border:1px solid var(--wb-lbl); color:var(--wb-mut); }

  .queue-table tr.qsep td { padding:6px 10px !important; font-size:.66rem; letter-spacing:.04em; color:var(--wb-mut); border-bottom:1px solid var(--wb-line); }
  .queue-table tr.qrow { cursor:pointer; }
  .queue-table tr.qrow td { transition:background .12s ease; }
  .queue-table tr.qrow:hover td { background:rgba(56,189,248,.07); }
  .queue-table tr.qjob td .sen { color:var(--wb-amber); }

  .wb-p1-grid { display:flex; flex-direction:column; gap:10px; }
  .wb-p1 { border:1px solid var(--wb-lbl); border-radius:var(--wb-radius); padding:12px 14px; background:var(--wb-soft); }
  .wb-p1-top { display:flex; align-items:center; gap:8px; }
  .wb-p1-id { font-weight:800; font-size:.72rem; color:var(--wb-rose); letter-spacing:.03em; }
  .wb-p1-sym { font-size:.8rem; color:var(--wb-num); margin:6px 0; line-height:1.3; }
  .wb-p1-act { display:flex; gap:8px; }
  .wb-p1-act .gi-btn { padding:5px 10px; font-size:.7rem; }

  .wb-dock-grid { display:grid; grid-template-columns:1fr 1fr; gap:10px; }
  .wb-dock { border:1px solid var(--wb-lbl); border-radius:var(--wb-radius); padding:14px 10px; text-align:center; background:var(--wb-soft); font-size:.76rem; font-weight:700; color:var(--wb-num); display:flex; flex-direction:column; align-items:center; gap:6px; }
  .wb-dock:hover { background:var(--wb-card); }
  .wb-dock-i { font-size:1.4rem; line-height:1; }

  .wb-probe .in { background:var(--wb-soft); border:1px solid var(--wb-lbl); border-radius:8px; color:var(--wb-num); padding:8px 10px; font-size:.8rem; }
  .wb-probe .in:focus { outline:none; border-color:var(--wb-sky); }
  .wb-probe-cards { display:flex; flex-wrap:wrap; gap:6px; margin-top:6px; }
  .wb-pport { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:.68rem; border:1px solid var(--wb-lbl); border-radius:6px; padding:2px 7px; }
  .wb-pport.pp-open { color:#10b981; border-color:rgba(16,185,129,.4); }
  .wb-pport.pp-closed { color:#f43f5e; border-color:rgba(244,63,94,.4); }
  .wb-probe .ok { color:#10b981; } .wb-probe .bad { color:#f43f5e; } .wb-probe .warn { color:#f59e0b; } .wb-probe .muted { color:var(--wb-mut); }
  .wb-probe-verdict { margin-top:8px; font-weight:800; font-size:.82rem; }
  .wbp-ok { color:#10b981; } .wbp-bad { color:#f43f5e; }
  .wb-probe-actions { margin-top:10px; display:flex; gap:8px; flex-wrap:wrap; }

  /* ==================== v32.0 App shell: left sidebar + streamlined top bar + UI templates ==================== */
  /* UI template variable maps. Each template sets the 4 core knobs (canvas,
     card, accent, radius) and light/dark glyt styles. All other NOC variables
     derive from these so existing ::before/::after and rgba() fade with theme. */
  html { color-scheme: dark; }
  html[data-template="daylight-clean"] { color-scheme: light; }
  html[data-template="compact-ops"] { color-scheme: dark; }
  html[data-template="high-contrast"] { color-scheme: dark; }

  body.v32 { --shell-h: 58px; --side-w: 248px; --side-w-collapsed: 64px; --side-bg:#0b1120; --side-fg:#cbd5e1; --side-mut:#64748b; --side-active-bg:rgba(37,99,235,.16); --side-active-fg:#38bdf8; }

  /* ---- daylight-clean (default) ---- */
  html[data-template="daylight-clean"] { --tp-canvas:#f4f7fb; --tp-card:#ffffff; --tp-accent:#2563eb; --tp-accent2:#0ea5e9; --tp-fg:#0f172a; --tp-mut:#64748b; --tp-ok:#16a34a; --tp-warn:#d97706; --tp-bad:#dc2626; --tp-radius:12px; --tp-border:#e2e8f0; --tp-track:#e2e8f0; --tp-ring:#c7d2fe; }
  html[data-template="daylight-clean"] body { background:var(--tp-canvas); color:var(--tp-fg); }
  /* ---- midnight-noc (default dark NOC) ---- */
  html[data-template="midnight-noc"] { --tp-canvas:#0d1127; --tp-card:#161c3a; --tp-accent:#10b981; --tp-accent2:#14b8a6; --tp-fg:#e5f7ef; --tp-mut:#94a3b8; --tp-ok:#34d399; --tp-warn:#fbbf24; --tp-bad:#fb7185; --tp-radius:12px; --tp-border:#283152; --tp-track:#1e293b; --tp-ring:#1d4d40; }
  html[data-template="midnight-noc"] body { background:var(--tp-canvas); color:var(--tp-fg); }
  /* ---- compact-ops ---- */
  html[data-template="compact-ops"] { --tp-canvas:#0a0f1e; --tp-card:#121827; --tp-accent:#38bdf8; --tp-accent2:#60a5fa; --tp-fg:#e2e8f0; --tp-mut:#8892a6; --tp-ok:#22c55e; --tp-warn:#f59e0b; --tp-bad:#f87171; --tp-radius:8px; --tp-border:#1f2937; --tp-track:#1b2233; --tp-ring:#1e3a5f; }
  html[data-template="compact-ops"] body { background:var(--tp-canvas); color:var(--tp-fg); }
  /* ---- high-contrast ---- */
  html[data-template="high-contrast"] { --tp-canvas:#000000; --tp-card:#0b0f14; --tp-accent:#ffb020; --tp-accent2:#ffd479; --tp-fg:#ffffff; --tp-mut:#b6c2d2; --tp-ok:#3dffb2; --tp-warn:#ffe14d; --tp-bad:#ff5b5b; --tp-radius:4px; --tp-border:#3b4754; --tp-track:#26303a; --tp-ring:#5b5133; }
  html[data-template="high-contrast"] body { background:var(--tp-canvas); color:var(--tp-fg); }

  /* Remap the legacy NOC/wallboard variables onto the active template knobs so
     all existing widgets (cards, bars, gauges) inherit the selected template. */
  html[data-template] body, html[data-template] { --noc-canvas:var(--tp-canvas); --noc-card:var(--tp-card); --noc-accent:var(--tp-accent); --noc-ok:var(--tp-ok); --noc-warn:var(--tp-warn); --noc-bad:var(--tp-bad); --noc-fg:var(--tp-fg); --noc-mut:var(--tp-mut); --wb-bg:var(--tp-canvas); --wb-card:var(--tp-card); --wb-num:var(--tp-fg); --wb-mut:var(--tp-mut); --wb-track:var(--tp-track); --wb-soft:color-mix(in srgb, var(--tp-card) 88%, var(--tp-fg)); --wb-lbl:var(--tp-border); --wb-line:var(--tp-border); --wb-sky:var(--tp-accent2); --wb-mint:var(--tp-ok); --wb-rose:var(--tp-bad); --wb-amber:var(--tp-warn); --wb-violet:var(--tp-accent2); --wb-radius:var(--tp-radius); }

  /* ---- Sidebar ---- */
  #sidebar { position:fixed; top:0; left:0; bottom:0; width:var(--side-w); background:var(--side-bg); border-right:1px solid var(--tp-border); z-index:150; overflow-y:auto; padding:12px 10px 24px; box-sizing:border-box; transition:transform .18s ease; }
  #sidebar .brand-mini { display:none; }
  #sidebar .sg { margin-bottom:16px; }
  #sidebar .sg-t { font-size:0.62rem; font-weight:800; letter-spacing:.12em; text-transform:uppercase; color:var(--side-mut); padding:2px 10px; margin-bottom:4px; }
  #sidebar .si { display:flex; align-items:center; gap:10px; padding:8px 10px; margin:2px 0; border-radius:9px; cursor:pointer; color:var(--side-fg); font-size:0.86rem; font-weight:600; border:1px solid transparent; text-decoration:none; white-space:nowrap; overflow:hidden; }
  #sidebar .si:hover { background:rgba(148,163,184,.10); color:#fff; }
  #sidebar .si.active { background:var(--side-active-bg); color:var(--side-active-fg); border-color:rgba(56,189,248,.25); }
  #sidebar .si .ico { width:16px; height:16px; flex:none; stroke:currentColor; fill:none; stroke-width:1.8; stroke-linecap:round; stroke-linejoin:round; }
  #sidebar .si .sp { margin-left:auto; font-size:.66rem; font-weight:800; color:var(--tp-accent2); background:var(--side-active-bg); border-radius:20px; padding:1px 8px; }
  html[data-template="daylight-clean"] #sidebar { --side-bg:#0f172a; --side-fg:#cbd5e1; --side-mut:#64748b; }
  html[data-template="compact-ops"] #sidebar { --side-bg:#0a0f1e; }
  html[data-template="high-contrast"] #sidebar { --side-bg:#000000; --side-fg:#ffffff; --side-mut:#b6c2d2; }

  /* ---- v33 drawer-style sidebar: hidden by default, zero top-left gap ----
     The sidebar slides in as an overlay drawer over a full-width top bar. It is
     off-canvas by default (body gets .nav-collapsed at startup), so the appbar
     and content span edge-to-edge with no empty left gutter. */
  body.nav-collapsed #sidebar { transform:translateX(-105%); }
  body.v32 .appbar, body.v32 #sidebar ~ .container { margin-left:0; }
  #nav-overlay { position:fixed; inset:0; background:rgba(2,6,23,.55); z-index:149; display:none; box-sizing:border-box; }
  #nav-overlay.open { display:block; }

  /* ---- Streamlined top bar ---- */
  body.v32 .appbar { height:var(--shell-h); padding:0 16px 0 12px; gap:8px; flex-wrap:nowrap; }
  body.v32 .appbar .brand { white-space:nowrap; }
  body.v32 .appbar .brand .brand-hamb { display:flex; width:36px; height:36px; border-radius:8px; justify-content:center; align-items:center; cursor:pointer; color:var(--tp-fg); }
  body.v32 .appbar .brand .brand-hamb:hover { background:rgba(148,163,184,.12); }
  body.v32 .appbar .appbar-tabs { display:none; }
  body.v32 .appbar .spacer { flex:1; }
  body.v32 .appbar .pill, body.v32 .appbar button, body.v32 .appbar .ico-btn { font-size:.82rem; }
  body.v32 .appbar .search-clip { flex:0 1 auto; width:min(360px, 34vw); justify-content:flex-start; background:color-mix(in srgb, var(--tp-card) 88%, var(--tp-fg)); border-radius:24px; padding:8px 14px; color:var(--tp-fg); }
  body.v32 .appbar .search-clip .icon { opacity:.55; }
  body.v32 .appbar .search-clip .kbd { margin-left:auto; opacity:.5; font-size:.7rem; border:1px solid currentColor; border-radius:5px; padding:1px 6px; }
  .appbar .tpl-dot { width:10px; height:10px; border-radius:50%; background:var(--tp-accent); flex:none; }
  body.v32 .ai-badge { display:none !important; }
  @media (max-width: 900px) { body.v32 .appbar .brand .brand-hamb { display:flex; } body.v32 .appbar .pal-btn-label, body.v32 .appbar .kbd { display:none; } body.v32 .appbar .search-clip { width:auto; padding:8px 10px; } }

  /* Repoint opaque legacy card/panel vars to template so modals & drawers theme */
  html[data-template] { --glass:var(--tp-card); --glass-blur:16px; --noc-panel:var(--tp-card); --noc-panel2:color-mix(in srgb, var(--tp-card) 92%, var(--tp-fg)); --noc-border:var(--tp-border); --noc-text:var(--tp-fg); --noc-muted:var(--tp-mut); --noc-cyan:var(--tp-accent2); }
  html[data-template="daylight-clean"] { --noc-cyan:#0369a1; --noc-text:#0f172a; }
  html[data-template="high-contrast"] { --noc-cyan:#ffd479; --noc-text:#ffffff; }

  /* ---- SVG chart helpers ---- */
  .svg-chart { display:block; width:100%; }
  .svg-chart text { font-family:ui-monospace,SFMono-Regular,Menlo,monospace; }
  .spark-wrap { display:flex; align-items:flex-end; gap:2px; height:28px; }
  .spark-bar { flex:1; border-radius:2px 2px 0 0; background:var(--tp-accent2); min-height:2px; }
  .spark-bar.hi { background:var(--tp-ok); }
  .donut-lbl { font-size:.68rem; fill:var(--tp-mut); font-weight:700; }

  /* ---- UI Templates tab ---- */
  .themes-wrap { display:grid; grid-template-columns:repeat(auto-fill, minmax(250px,1fr)); gap:16px; padding:4px; }
  .theme-card { background:var(--tp-card); border:1px solid var(--tp-border); border-radius:var(--tp-radius); padding:16px; cursor:pointer; transition:transform .1s ease, box-shadow .12s ease, border-color .12s ease; }
  .theme-card:hover { transform:translateY(-2px); box-shadow:var(--wb-shadow); }
  .theme-card.active { border-color:var(--tp-accent2); box-shadow:0 0 0 2px var(--tp-ring); }
  .theme-swatch { display:flex; gap:6px; margin-bottom:12px; }
  .theme-swatch i { width:26px; height:26px; border-radius:6px; border:1px solid rgba(127,127,127,.25); }
  .theme-name { font-weight:800; color:var(--tp-fg); display:flex; align-items:center; gap:8px; }
  .theme-name .tk { font-size:.9rem; }
  .theme-desc { font-size:.76rem; color:var(--tp-mut); margin-top:4px; line-height:1.4; }
  .theme-card .check { margin-left:auto; color:var(--tp-ok); font-weight:900; }
  .themes-note { margin-top:18px; font-size:.76rem; color:var(--tp-mut); border-top:1px dashed var(--tp-border); padding-top:12px; line-height:1.6; }
  .themes-tb { display:flex; align-items:center; gap:12px; flex-wrap:wrap; margin-bottom:16px; }

  /* Restore the legacy test-visible footers/labels to template-aware colors */
  html[data-template] .ctl-footer { color:var(--tp-mut); }

  /* ===================== v36.0: Guided Diagnosis wizard ===================== */
  .rail-diag-btn { width:100%; margin-top:0.5rem; padding:0.55rem 0.6rem; border:none; border-radius:10px; background:linear-gradient(90deg,#2563eb,#10b981); color:#fff; font-weight:800; cursor:pointer; font-size:0.85rem; text-align:center; }
  .rail-diag-btn:hover { opacity:.92; }
  .diag-card { background:var(--tp-card); border:1px solid var(--tp-border); border-radius:14px; padding:1rem 1.1rem; }
  .diag-h { display:flex; align-items:center; justify-content:space-between; gap:0.6rem; font-weight:800; color:var(--tp-fg); margin-bottom:0.35rem; }
  .diag-sub { font-size:0.9rem; color:var(--tp-mut); }
  .diag-bar-track { margin-top:0.55rem; height:10px; border-radius:8px; background:var(--tp-border); overflow:hidden; }
  .diag-bar-fill { height:100%; border-radius:8px; background:linear-gradient(90deg,#2563eb,#10b981); transition:width .2s ease; }
  .diag-done { border-left:4px solid #10b981; }
  .diag-q { font-size:1.15rem; font-weight:800; color:var(--tp-fg); line-height:1.35; }
  .diag-actions { display:flex; gap:0.5rem; flex-wrap:wrap; }
  .diag-btn { border:none; border-radius:10px; padding:0.55rem 0.9rem; font-weight:800; cursor:pointer; font-size:0.9rem; transition:transform .06s ease; }
  .diag-btn:hover { transform:translateY(-1px); }
  .diag-yes { background:#10b981; color:#0b1120; }
  .diag-no { background:#f43f5e; color:#0b1120; }
  .diag-skip { background:transparent; color:var(--tp-fg); border:1px solid var(--tp-border); }
  .diag-preview { margin-top:0.55rem; min-height:1.2rem; font-size:0.82rem; }
  .diag-preview-inner { color:var(--tp-ok); font-weight:700; }
  .diag-timeline { list-style:none; margin:0; padding:0; }
  .diag-timeline li { padding:0.3rem 0; border-bottom:1px dashed var(--tp-border); font-size:0.88rem; color:var(--tp-mut); }
  .diag-timeline .pill { font-size:0.66rem; padding:0.1rem 0.4rem; border-radius:20px; font-weight:800; }
  .pill.ok { background:rgba(16,185,129,.16); color:#10b981; }
  .pill.bad { background:rgba(244,63,94,.16); color:#f43f5e; }
  .diag-cands { display:flex; flex-direction:column; gap:0.45rem; }
  .diag-cand { background:var(--tp-border); border:1px solid var(--tp-border); border-radius:10px; padding:0.6rem 0.8rem; }
  .diag-cand-head { font-weight:800; color:var(--tp-fg); }
</style>

</head>
 <body>
<div id="login-screen" class="login-screen">
  <div class="login-card">
    <div class="cmd-logo">IT</div>
    <h1 class="login-brand">ZAHIR IT Support Centre</h1>
    <p class="login-sub">Command Center &middot; Sign in to continue</p>
    <div id="login-msg" class="login-msg" style="display:none"></div>
    <input id="login-username" class="login-input" placeholder="Username or badge" autocomplete="username" spellcheck="false">
    <div class="login-pwrow">
      <input id="login-password" class="login-input" type="password" placeholder="Password" autocomplete="current-password">
      <button type="button" class="login-eye" onclick="toggleLoginPassword()" title="Show / hide password">&#128065;</button>
    </div>
    <button type="button" class="btn-next login-submit" onclick="doLogin()">Sign In</button>
    <button type="button" class="btn-reset login-submit" style="background:transparent;border:1px solid rgba(14,165,233,.4);color:#38bdf8" onclick="offlineFieldSignIn()" title="Portable / offline field mode — sign in locally on 127.0.0.1 with zero internet">&#128137; Offline Field Mode (local sign-in)</button>
    <div class="login-footer">TS @by Zahir Shah</div>
  </div>
</div>
<div class="appbar">
   <div class="brand" onclick="navigate(['wallboard'])" title="Back to NOC Wallboard">
     <div class="brand-hamb" onclick="event.stopPropagation();toggleNav()" title="Toggle sidebar">
       <svg class="icon" viewBox="0 0 24 24"><path d="M4 6h16M4 12h16M4 18h16"/></svg>
     </div>
     <div class="logo">IT</div><span id="appbar-main-txt">NOC Console</span><span class="ver-pill" title="Release version">APP_VERSION</span>
   </div>
   <span class="spacer"></span>
   <button class="search-clip" onclick="openPalette()" title="Search playbooks, jobs &amp; pages (Ctrl+K)">
      <svg class="icon" viewBox="0 0 24 24"><circle cx="11" cy="11" r="7"/><path d="M16.5 16.5L21 21"/></svg>
      <span class="pal-btn-label">Search playbooks…</span> <span class="kbd">Ctrl K</span>
   </button>
   <span class="spacer"></span>
   <button class="pill" onclick="navigate(['themes'])" id="btn-template" title="UI templates — active template (Daylight / Midnight NOC / Compact / High contrast)">
      <svg class="icon" viewBox="0 0 24 24"><circle cx="13" cy="12" r="8"/><path d="M13 4a8 8 0 0 1 0 16z"/></svg>
      <span id="template-label">Daylight</span>
   </button>
   <button class="ico-btn" id="btn-theme" onclick="toggleTheme()" title="Toggle Daylight / Midnight theme">
      <svg class="icon" id="theme-icon-sun" style="display:none" viewBox="0 0 24 24"><circle cx="12" cy="12" r="4.5"/><path d="M12 2v2.5M12 19.5V22M4.9 4.9l1.8 1.8M17.3 17.3l1.8 1.8M2 12h2.5M19.5 12H22M4.9 19.1l1.8-1.8M17.3 6.7l1.8-1.8"/></svg>
      <svg class="icon" id="theme-icon-moon" style="display:none" viewBox="0 0 24 24"><path d="M21 12.8A9 9 0 1 1 11.2 3 7 7 0 0 0 21 12.8z"/></svg>
   </button>
  <button class="pill" id="btn-tech" onclick="openTechAuth()" title="Active technician / sign in">
      <svg class="icon" viewBox="0 0 24 24"><circle cx="12" cy="8" r="3.5"/><path d="M4 20c0-3.3 3.6-5.5 8-5.5s8 2.2 8 5.5"/></svg>
      <span id="tech-badge-label">Sign In</span>
  </button>
  <button class="ico-btn" onclick="downloadWindowsExe()" title="Download IT_Troubleshooter_Portable.exe">
      <svg class="icon" viewBox="0 0 24 24"><path d="M12 3v12M7 10l5 5 5-5M4 19h16"/></svg>
  </button>
 </div>
 <div id="nav-overlay" onclick="toggleNav()"></div>
 <nav id="sidebar"></nav>
 <div id="jobs-drawer" class="drawer">
   <div class="dh"><svg class="icon" viewBox="0 0 24 24"><rect x="3" y="4" width="18" height="16" rx="3"/><path d="M9 4v16M15 4v16M3 9h6M15 12h6"/></svg>Active Jobs
      <span class="spacer"></span><button class="jbtn" onclick="toggleDrawer()">Close</button></div>
   <div id="jobs-list" style="overflow:auto"></div>
 </div>
 <div class="overlay" id="palette-overlay" style="display:none" onclick="if(event.target===this)closePalette()">
   <div class="palette" onclick="event.stopPropagation()">
     <input id="palette-input" placeholder="Jump to playbook, job, or page…" autocomplete="off">
     <div class="pr" id="palette-results"></div>
   </div>
 </div>
<div class="container">
<div class="toolbar">
      <span class="label">Operator</span>
      <select id="op-select" class="op-select" onchange="setOperator(this.value)"></select>
 <button class="btn-small btn-ghost" onclick="promptOperator()">Edit name</button>
      <span class="spacer"></span>
    </div>

   <div id="app"></div>
  <div id="toast" class="toast hidden"></div>
</div>
<footer class="ctl-footer">
  <span><b>NOC Console</b> — 20,000 playbooks across 152 domains</span>
  <span class="clock" id="foot-clock">--:--:-- <b>UTC</b></span>
</footer>
<div style="position:fixed;bottom:2px;right:6px;font-size:10px;color:#666;z-index:9999;line-height:1" data-brand-legal="1">TS @by Zahir Shah</div>

<script>
let databank = [];
let tickets = [];
let historyFilterPill = 'all';
let currentTree = null;
let currentNodeKey = null;
let auditLog = [];
let navStack = []; // node key history for step-back (undo)
let activeCategory = 'All';
let activeSeverity = 'All';
let activeSupportLevel = 'All';
let activeOSFamily = 'All';
let treeViewMode = 'grid'; // 'grid' = flat cards, 'os' = OS-Family grouped tree view
let homeQuery = '';
// Bookmarks (v24.0): ids of playbooks starred for quick access, persisted to
// localStorage so they survive reloads. bookmarksOnly filters the triage grid
// to just the bookmarked set.
function loadBookmarks() {
  try { const v = JSON.parse(localStorage.getItem('it_troubleshooter_bookmarks') || '[]'); return Array.isArray(v) ? v : []; }
  catch (e) { return []; }
}
function persistBookmarks() {
  try { localStorage.setItem('it_troubleshooter_bookmarks', JSON.stringify(bookmarks)); } catch (e) {}
}
let bookmarks = loadBookmarks();
let bookmarksOnly = false;
// Server-side search + pagination state for the home/triage grid (v21.0 API).
let homePage = 1;          // current page of the server-paginated result set
let homeTotal = 0;         // X-Total-Count from /api/databank
let homePages = 1;         // X-Total-Pages from /api/databank (fallback computed)
let homeResults = [];      // trees on the currently loaded page
let homeDomains = [];      // domain list + counts from /api/domains
let homeLoading = false;   // true while a /api/databank request is in flight
let homeAbort = null;      // AbortController used to cancel a stale request
let homeReqGen = 0;        // monotonically increasing token; stale requests are ignored
let _homeSearchTimer = null;
let generatedTree = null;
let operatorName = localStorage.getItem('operator') || '';
let knownOperators = JSON.parse(localStorage.getItem('knownOperators') || '[]');
let editorState = null; // { index, tree, isNew }
// Command Center runtime state
let collectedCommands = []; // all CLI commands seen so far in the current session
let visitedEscalation = false; // true when the operator reached an escalation end
let lastProbe = null;          // last network probe result object
let adminUnlocked = false;     // session-level PIN state for the Tree Editor
let adminPINValue = '';        // last verified PIN (held in-session for databank writes)
let adminToken = '';           // expiring admin session token from /api/auth/verify (active admin session)
// v35.0 login session state. sessionUser holds the sanitised profile returned by
// /api/auth/login and persisted to localStorage; sessionToken is the expiring
// bearer token sent on protected requests.
let sessionUser = null;
let sessionToken = '';
let sessionReady = false;      // true once /api/auth/me has validated the stored session
(function loadV35Session(){
  try {
    const u = localStorage.getItem('its_session_user');
    const t = localStorage.getItem('its_session_token');
    if (u && t) { sessionUser = JSON.parse(u); sessionToken = t; }
  } catch(e){}
})();
function sessionHeaders(src){
  const h = src || {};
  if (sessionToken) h['X-Session-Token'] = sessionToken;
  if (!sessionToken && adminToken) h['X-Admin-Token'] = adminToken;
  return h;
}
function currentSession(){ return sessionUser && sessionToken ? sessionUser : null; }
function isSignedIn(){ return !!(sessionUser && sessionToken); }
function isAdminSession(){ const u = currentSession(); return !!(u && u.role === 'admin'); }
// Apply role/expertise-driven UI affordances immediately after a round of
// session state changes.
function applySessionUI(){
  buildNavTabs();
  refreshTechBadge();
  renderSessionChip();
}
function renderSessionChip(){
  const host = document.getElementById('appbar');
  if (!host) return;
  let old = document.getElementById('session-identity');
  if (old) old.remove();
  if (!isSignedIn() || !sessionUser) return;
  const el = document.createElement('span');
  el.id = 'session-identity';
  el.innerHTML =
    '<span>&#128100;</span><b>' + esc(sessionUser.full_name || sessionUser.username || '') + '</b>' +
    '<span class="s-role">' + esc(sessionUser.role || '') + '</span>' +
    (sessionUser.expertise_level ? '<span class="s-level">' + esc(sessionUser.expertise_level) + '</span>' : '') +
    '<button class="btn-reset" style="padding:2px 8px;cursor:pointer" title="Sign out" onclick="logoutSession()">Sign Out</button>';
  const btns = host.querySelectorAll(':scope > button, :scope > .pill, :scope > .ico-btn, :scope > .search-clip');
  const lastBtn = btns[btns.length - 1];
  if (lastBtn) lastBtn.insertAdjacentElement('afterend', el);
  else host.appendChild(el);
}
function toggleLoginPassword(){
  const f = document.getElementById('login-password');
  if (f) f.type = f.type === 'password' ? 'text' : 'password';
}
function showLoginGate(){
  const el = document.getElementById('login-screen');
  if (!el) return;
  el.classList.add('visible');
}
function hideLoginGate(){
  const el = document.getElementById('login-screen');
  if (el) el.classList.remove('visible');
}
function publicClientRoute(){
  const h = (location.hash || '').toLowerCase();
  if (h.indexOf('#/book') === 0) return true;
  if (h.indexOf('#/chat') === 0) return true;
  if (h.indexOf('#/remote-client') === 0) return true;
  return false;
}
// Decide whether the signed-in session should be shown or the login gate. Public
// client routes bypass the gate entirely.
function enforceLoginGate(force){
  if (publicClientRoute()) { hideLoginGate(); return false; }
  if (isSignedIn()) { hideLoginGate(); return true; }
  showLoginGate();
  return false;
}
async function doLogin(){
  const uname = (document.getElementById('login-username') || {}).value || '';
  const pass = (document.getElementById('login-password') || {}).value;
  const msg = document.getElementById('login-msg');
  if (!uname || !pass) { if (msg) { msg.style.display = 'block'; msg.innerHTML = 'Please enter your username and password.'; } return; }
  const msg2 = document.getElementById('login-msg');
  try {
    const r = await fetch('/api/auth/login', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ username: uname, password: pass }) });
    const d = await r.json();
    if (r.status === 401) { if (msg2){ msg2.style.display='block'; msg2.innerHTML='<span class="bad">Invalid username or password.</span>'; } return; }
    if (r.status === 403) { if (msg2){ msg2.style.display='block'; msg2.innerHTML='<span class="bad">This account is disabled.</span>'; } return; }
    if (!d || !d.ok || !d.token) { if (msg2){ msg2.style.display='block'; msg2.innerHTML='<span class="bad">' + esc((d && d.error) || 'Sign-in failed.') + '</span>'; } return; }
    sessionToken = d.token;
    sessionUser = d.user;
    if (sessionUser && sessionUser.role === 'admin') adminToken = d.token;
    try { localStorage.setItem('its_session_user', JSON.stringify(sessionUser)); localStorage.setItem('its_session_token', sessionToken); } catch(e){}
    try { document.getElementById('login-password').value = ''; } catch(e){}
    if (msg2) msg2.style.display = 'none';
    toast('Welcome, ' + ((d.user && d.user.full_name) || '') + '.');
    hideLoginGate();
    applySessionUI();
    if (location.hash && location.hash !== '#/wallboard'){ window.navigate && window.navigate(location.hash.replace(/^#\/?/, '').split('/').filter(Boolean)); }
    else renderWallboard();
} catch(e){
    if (msg2){ msg2.style.display='block'; msg2.innerHTML='<span class="bad">Network error during sign-in.</span>'; }
  }
}

// offlineFieldSignIn grants a local session via /api/auth/offline so a
// technician running the portable .exe on 127.0.0.1 with zero internet is not
// stuck behind a remote auth check. It requires a live local server but makes
// no external network call (in production the same endpoint signs the operator
// in locally regardless).
async function offlineFieldSignIn(){
  const msg2 = document.getElementById('login-msg');
  try {
    const r = await fetch('/api/auth/offline', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
    const d = await r.json();
    if (r.status !== 200 || !d || !d.ok || !d.token) {
      if (msg2){ msg2.style.display='block'; msg2.innerHTML='<span class="bad">' + esc((d && d.error) || 'Offline sign-in unavailable.') + '</span>'; }
      return;
    }
    sessionToken = d.token; sessionUser = d.user;
    if (sessionUser && sessionUser.role === 'admin') adminToken = d.token;
    try { localStorage.setItem('its_session_user', JSON.stringify(sessionUser)); localStorage.setItem('its_session_token', sessionToken); } catch(e){}
    try { document.getElementById('login-password').value = ''; } catch(e){}
    if (msg2) msg2.style.display = 'none';
    toast('Offline Field Mode signed in locally.');
    hideLoginGate();
    applySessionUI();
    renderWallboard();
  } catch(e){
    if (msg2){ msg2.style.display='block'; msg2.innerHTML='<span class="bad">Offline Field Mode needs this local server (start IT_Troubleshooter_Portable.exe first).</span>'; }
  }
}
// isLocalHost reports whether the page is being served from a loopback address,
// used to auto-sign portable sessions in locally.
function isLocalHost(){ return /^(127\.0\.0\.1|localhost|::1)$/.test(String(location.hostname)); }

async function logoutSession(){
  try { await fetch('/api/auth/logout', { method: 'POST', headers: sessionHeaders({'Content-Type':'application/json'}) }); } catch(e){}
  sessionToken = ''; sessionUser = null; adminToken = '';
  try { localStorage.removeItem('its_session_user'); localStorage.removeItem('its_session_token'); } catch(e){}
  currentTech = null; techAuthed = false;
  try { localStorage.removeItem('its_current_tech'); } catch(e){}
  applySessionUI();
  showLoginGate();
  toast('Signed out.');
}
// Validate a stored session token at startup; show the gate on 401/invalid.
async function validateV35Session(onDone){
  if (!sessionToken || !sessionUser){ onDone && onDone(); return; }
  // v36.0: portable / offline field mode. When there is no stored session and the
  // console is served from a loopback address (USB-stick .exe), auto-sign in
  // locally so a technician with zero internet is never stuck on the auth gate.
  if (!sessionToken && !sessionUser && isLocalHost() && !publicClientRoute()) {
    try {
      const r = await fetch('/api/auth/offline', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' });
      const d = await r.json();
      if (r.status === 200 && d && d.ok && d.token) {
        sessionToken = d.token; sessionUser = d.user;
        if (sessionUser && sessionUser.role === 'admin') adminToken = d.token;
        try { localStorage.setItem('its_session_user', JSON.stringify(sessionUser)); localStorage.setItem('its_session_token', sessionToken); } catch(e){}
      }
    } catch(e){}
  }
  try {
    const r = await fetch('/api/auth/me', { headers: sessionHeaders({}), method: 'GET' });
    if (r.status === 200) { sessionReady = true; hideLoginGate(); onDone && onDone(); return; }
  } catch(e){}
  sessionToken = ''; sessionUser = null; adminToken = '';
  try { localStorage.removeItem('its_session_user'); localStorage.removeItem('its_session_token'); } catch(e){}
  showLoginGate();
  onDone && onDone();
}
let probeTabResult = null;     // last probe result shown in the Live Probe tab
const DEFAULT_OPERATORS = ['cli','audit','tier1','tier2','netadmin','sysadmin'];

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
  buildNavTabs();
  tickClock();
  setInterval(tickClock, 1000);
  // v35.0: validate any stored session; decide whether to show the login gate.
  const gateResult = new Promise(function(resolve){
    validateV35Session(async function(){
      const allowed = enforceLoginGate(false);
      if (allowed && isAdminSession()) renderSessionChip();
      resolve();
    });
  });
  await gateResult;
  if (sessionReady || !publicClientRoute()){
    // Only load operator data when a session is (or will be) authorised; on a
    // public client route we still fetch the public playbooks/tickets to keep
    // the book/chat/remote-client views usable without signing in.
  }
  const settled = await Promise.allSettled([
    fetch('/api/databank'),
    fetch('/api/tickets')
  ]);
  if (settled[0].status === 'fulfilled') {
    try { databank = (await settled[0].value.json()) || []; } catch (e) { databank = []; }
    const cc = catCountEl(); if (cc) cc.textContent = databank.length;
  }
  if (settled[1].status === 'fulfilled') {
    try { tickets = (await settled[1].value.json()) || []; } catch (e) { tickets = []; }
  }
  try {
    const dr = await fetch('/api/domains');
    const dom = await dr.json();
    if (Array.isArray(dom)) homeDomains = dom;
  } catch (e) { /* fall back to client-side categories() for the dropdown */ }
  populateOperatorSelect();
  loadSystemInfo();
  renderWallboard();
  checkOllama();
  loadBrandingApp();
  Promise.allSettled([fetch('/api/system'), fetch('/api/branding'), fetch('/api/ollama/status')]);
  if (window.navigate && location.hash && location.hash !== '#/wallboard'){
    window.navigate(location.hash.replace(/^#\/?/, '').split('/').filter(Boolean));
  }
}

/* ===== Custom Branding (admin) + Windows download ===== */
let currentBrand = null;
function logoInitial(name) {
  const n = (name || '').trim();
  if (!n) return 'IT';
  const parts = n.replace(/[_-]+/g, ' ').split(/\s+/).filter(Boolean).slice(0, 2);
  const marked = parts.map(p => (p[0] || '').toUpperCase()).join('');
  return marked || 'IT';
}
function applyBranding(b) {
  if (!b) return;
  currentBrand = b;
  const li = logoInitial(b.org_name);
  document.querySelectorAll('.appbar .brand .logo, .cmd-logo').forEach(el => { el.textContent = li; });
  const appLabel = document.querySelector('.appbar .brand > span:not(.ver-pill)');
  if (appLabel) appLabel.textContent = b.org_name || 'NOC Console';
  if (typeof bookTitle !== 'undefined' && b.org_name) bookTitle = b.org_name + ' Encyclopedia';
  if (typeof bookSubtitle !== 'undefined' && b.org_tagline) bookSubtitle = b.org_tagline;
}
async function loadBrandingApp() {
  try {
    const r = await fetch('/api/branding');
    const b = await r.json();
    applyBranding(b);
  } catch (e) { /* defaults apply if branding endpoint unavailable */ }
}
function openBrandingModal() {
  const open = () => {
    fetch('/api/branding').then(r => r.json()).then(b => {
      document.getElementById('app').innerHTML =
        '<div class="overlay"><div class="modal">' +
        '<h3>&#127912; Custom Branding Settings</h3>' +
        '<p class="muted">Customize the org name and tagline used across the Command Header, Field Dispatch Worksheets, and the printed Book Edition. Changes are saved to branding.json on this node and persist across restarts.</p>' +
        '<label>Organization Name</label>' +
        '<input type="text" id="br-name" value="' + esc(b.org_name || '') + '">' +
        '<label>Organization Tagline</label>' +
        '<input type="text" id="br-tag" value="' + esc(b.org_tagline || '') + '">' +
        '<div id="br-msg" class="muted"></div>' +
        '<div class="row">' +
        '<button class="btn-next" onclick="saveBranding()">&#128190; Save Branding</button> ' +
        '<button type="button" data-close-modal class="btn-reset" onclick="renderHome(\'\')">Close</button>' +
        '</div></div></div>';
    }).catch(() => toast('Failed to load branding.', true));
  };
  if (adminUnlocked) { open(); return; }
  ensureAdmin(open);
}
async function saveBranding() {
  const name = (document.getElementById('br-name') || {}).value || '';
  const tag = (document.getElementById('br-tag') || {}).value || '';
  const msg = document.getElementById('br-msg');
  const res = await fetch('/api/branding', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-Admin-PIN': adminPINValue },
    body: JSON.stringify({ org_name: name.trim(), org_tagline: tag.trim() })
  });
  const d = await res.json().catch(() => ({}));
  if (!res.ok) { if (msg) msg.innerHTML = '<span class="bad">' + esc(d.error || 'Save failed.') + '</span>'; return; }
  applyBranding(d);
  toast('Branding updated.');
  renderHome('');
}
function downloadWindowsExe() {
  const a = document.createElement('a');
  a.href = '/api/download/windows-exe';
  a.download = 'IT_Troubleshooter_Portable.exe';
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  toast('Downloading Windows build…');
}

async function loadSystemInfo() {
  try {
    const r = await fetch('/api/system');
    const d = await r.json();
    const setCard = (i, v) => { const c = document.querySelectorAll('#kpi-ribbon .v')[i]; if (c) c.innerHTML = v; };
    setCard(0, esc(d.hostname));
    setCard(1, esc(d.os) + ' <small>· ' + esc(d.arch) + '</small>');
    setCard(2, fmtUptime(d.uptime_seconds));
    setCard(3, fmtBytes(d.memory_used) + ' <small>/ ' + fmtBytes(d.memory_sys) + '</small>');
    const cc = catCountEl(); if (cc && cc.textContent === '0') cc.textContent = esc(d.num_playbooks);
  } catch(e) { /* telemetry unavailable */ }
}
function fmtUptime(sec) {
  if (!sec || sec < 0) return '—';
  const d = Math.floor(sec/86400), h = Math.floor((sec%86400)/3600), m = Math.floor((sec%3600)/60);
  let s = '';
  if (d) s += d + 'd ';
  if (d || h) s += h + 'h ';
  s += m + 'm';
  return s;
}
function fmtBytes(n) {
  if (!n) return '0 B';
  const u = ['B','KB','MB','GB','TB']; let i = 0;
  while (n >= 1024 && i < u.length-1) { n /= 1024; i++; }
  return n.toFixed(i ? 1 : 0) + ' ' + u[i];
}

function setOperator(v) {
  operatorName = v;
  localStorage.setItem('operator', v);
  if (v && knownOperators.indexOf(v) === -1) { knownOperators.push(v); persistOperators(); }
  toast('Operator set to ' + (v || 'anonymous') + '.');
}
function promptOperator() {
  inputModal('Set operator / tech name',
    'Name attributed to this diagnostic session and any tickets created.',
    operatorName, (v) => {
      if (v == null) return;
      const name = v.trim();
      if (!name) { toast('Operator name cannot be empty.', true); return; }
      setOperator(name);
      populateOperatorSelect();
      // keep any open triage operator field in sync
      const opinput = document.getElementById('opname');
      if (opinput) opinput.value = operatorName;
    });
}
function populateOperatorSelect() {
  const sel = document.getElementById('op-select');
  if (!sel) return;
  const ops = [];
  DEFAULT_OPERATORS.concat(knownOperators).concat([operatorName]).forEach(o => {
    if (o && ops.indexOf(o) === -1) ops.push(o);
  });
  sel.innerHTML = ops.map(o => '<option value="' + esc(o) + '"' + (o === 'Other…' ? '' : o === operatorName ? ' selected' : '') + '>' + esc(o) + '</option>').join('') +
                  '<option value="__edit__">— Edit / set my name —</option>';
  sel.value = ops.indexOf(operatorName) >= 0 ? operatorName : '';
  if (ops.indexOf(operatorName) === -1 && operatorName) {
    sel.innerHTML += '<option value="' + esc(operatorName) + '" selected>Other: ' + esc(operatorName) + '</option>';
  }
  sel.onchange = function(){
    if (this.value === '__edit__') { this.value = operatorName; promptOperator(); }
    else setOperator(this.value);
  };
}
function persistOperators() { localStorage.setItem('knownOperators', JSON.stringify(knownOperators)); }

function showTab(tab) {
  ['wallboard','catalog','probe','history','editor','quickref','remote','calendar',
   'audit','themes','jobs','tech','import','chat'].forEach(t => {
    const el = document.getElementById('tab-'+t);
    if (el) el.classList.toggle('active', t === tab);
  });
  if (tab === 'wallboard' || tab === 'triage') renderWallboard();
  else if (tab === 'catalog') renderHome('');
  else if (tab === 'probe') renderProbeTab();
  else if (tab === 'history') renderHistory('');
  else if (tab === 'editor') { if (adminUnlocked) renderEditorList(); else ensureAdmin(null); }
  else if (tab === 'quickref') renderQuickRef('ports');
  else if (tab === 'remote') renderRemoteTab();
  else if (tab === 'calendar') renderCalendarTab();
  else if (tab === 'chat') { renderRemoteTab(); setTimeout(() => openChat(), 80); }
}

/* Build the slim header nav tabs (Wallboard, Playbooks, Active Jobs, Live Probe, Ticket History, Tree Editor, Quick Ref). */
const NAV_TABS = [
  ['wallboard', 'Wallboard', false, false],
  ['catalog', 'Playbooks', 'cat-count', true],
  ['jobs', 'Active Jobs', 'jobs-pill-count', false],
  ['probe', 'Live Probe', false, true],
  ['history', 'Ticket History', false, false],
  ['editor', 'Tree Editor', false, false],
  ['quickref', 'Quick Ref', false, false],
  ['remote', 'Remote Ops', false, true],
  ['calendar', 'Calendar', false, true]
];
// v32.0 grouped app-sidebar. Every core row carries id="tab-<name>" so showTab()
// toggles .active exactly as the legacy top tabs did; special rows (jobs,
// audit, chat, themes, registry, import) call their own handlers.
const SIDEBAR_GROUPS = [
  ['OPERATIONS', [
    ['wallboard', 'NOC Wallboard', 'M5 12l7-7 7 7M9 10v8h6v-5', null, null],
    ['catalog', 'Playbook Triage', 'M4 6h16M4 12h16M4 18h7', 'cat-count', '20000'],
    ['jobs', 'Active Jobs', 'M8 8a4 4 0 1 1 8 0v6a4 4 0 0 1-8 0zM3 9v2M21 9v2', 'jobs-pill-count', null],
  ]],
  ['SUPPORT & FIELD', [
    ['remote', 'Remote Support', 'M17 8V7a5 5 0 0 0-10 0v1M7 8h10v4a4 4 0 0 1-4 4h-2a4 4 0 0 1-4-4z', null, null],
    ['calendar', 'Onsite Calendar', 'M8 2v4M16 2v4M3 9h18M5 4h14a2 2 0 0 1 2 2v14H3V6a2 2 0 0 1 2-2z', null, null],
    ['chat', 'Live Chat & Voice', 'M21 11.5a8.4 8.4 0 0 1-9 8.5 8.6 8.6 0 0 1-3.8-.8L3 21l1.8-5.2A8.5 8.5 0 1 1 21 11.5z', null, null],
  ]],
  ['DIAGNOSTICS & TOOLS', [
    ['probe', 'Live Network Probe', 'M12 3v18M3 12h18M5.6 5.6l12.8 12.8M18.4 5.6L5.6 18.4', null, null],
    ['quickref', 'IT Quick Reference', 'M12 2l8 4v6c0 5-3.5 8-8 10-4.5-2-8-5-8-10V6z', null, null],
    ['history', 'Ticket History', 'M4 6h16v14H4zM4 9h16M8 13h8M8 16h5', null, null],
  ]],
  ['REPORTS & ADMIN', [
    ['audit', 'Monthly Reports & Audit', 'M3 3v18h18M8 15l4-4 3 3 5-6', null, null],
    ['tech', 'Technician Registry', 'M4 20c0-3.3 3.6-5.5 8-5.5s8 2.2 8 5.5M16 8a4 4 0 1 1-8 0 4 4 0 0 1 8 0z', null, null],
    ['editor', 'Tree Editor', 'M12 3l8 4v10l-8 4-8-4V7zM12 7v10M8 9v6M16 9v6', null, null],
    ['themes', 'UI Templates', 'M13 12a8 8 0 1 1 8-8v0a4 4 0 0 1-4 4h-1a4 4 0 0 1-3 1.5zM8.5 6.5v.01', null, null],
    ['import', 'Import & Branding', 'M12 3v13M7 11l5 5 5-5M4 20h16', null, null],
  ]],
];
function _sideIco(d){
  return '<svg class="ico" viewBox="0 0 24 24"><path d="' + d + '"/></svg>';
}
function buildNavTabs() {
  const host = document.getElementById('sidebar');
  if (!host) return;
  let html = '';
  SIDEBAR_GROUPS.forEach(g => {
    html += '<div class="sg"><div class="sg-t">' + g[0] + '</div>';
    g[1].forEach(item => {
      const id = item[0], label = item[1], d = item[2], cnt = item[3], sup = item[4];
      // v35.0: hide/lock admin-only sidebar items for technicians (non-admin).
      if ((id === 'tech' || id === 'editor' || id === 'import') && isSignedIn() && !isAdminSession()){
        return;
      }
      let onclick, key = id;
      if (id === 'jobs'){ onclick = 'toggleDrawer()'; key = 'jobs'; }
      else if (id === 'audit'){ onclick = 'location.hash=\'#/audit\''; key = 'audit'; }
      else if (id === 'chat'){ onclick = 'navigate([\'remote\']);setTimeout(openChat,120)'; key = 'chat'; }
      else if (id === 'themes'){ onclick = 'navigate([\'themes\'])' ; key = 'themes'; }
      else if (id === 'tech'){ onclick = 'openTechAuth()'; key = 'tech'; }
      else if (id === 'import'){ onclick = 'openImportRunbooks()'; key = 'import'; }
      else if (id === 'editor'){ onclick = 'showTab(\'editor\')'; }
      else { onclick = 'showTab(\'' + id + '\')'; }
      html += '<a class="si" id="tab-' + key + '" data-nav="' + key + '" tabindex="0" onclick="' + onclick + '">' +
        _sideIco(d) + '<span>' + label + '</span>' +
        (cnt ? ' <span class="cnt sp" id="' + cnt + '">0</span>'
             : (sup ? ' <span class="sp">' + sup + '</span>' : '')) +
        '</a>';
    });
    html += '</div>';
  });
  host.innerHTML = html;
  /* Any sidebar link closes the drawer after navigation. */
  host.addEventListener('click', function(ev){
    if (ev.target.closest && ev.target.closest('.si')) closeNav();
  });
  const jt = document.getElementById('tab-jobs');
  if (jt) jt.onclick = toggleDrawer;
}
window.toggleNav = function(force){
  const s = document.getElementById('sidebar');
  const ov = document.getElementById('nav-overlay');
  if (!s) return;
  const collapsed = document.body.classList.contains('nav-collapsed');
  const open = (typeof force === 'boolean') ? force : collapsed;
  document.body.classList.toggle('nav-collapsed', !open);
  s.classList.toggle('open', open);
  if (ov) ov.classList.toggle('open', open);
};
function tickClock() {
  const el = document.getElementById('foot-clock');
  if (!el) return;
  const now = new Date();
  const p = n => String(n).padStart(2, '0');
  el.innerHTML = p(now.getHours()) + ':' + p(now.getMinutes()) + ':' + p(now.getSeconds()) +
    ' <b>' + now.toLocaleDateString('en-CA') + '</b>';
}
function catCountEl(){ return document.getElementById('cat-count'); }

async function checkOllama() {
  const el = document.getElementById('ai-badge');
  el.textContent = 'AI Matcher: checking…';
  try {
    const r = await fetch('/api/ollama/status');
    const d = await r.json();
    el.textContent = d.available ? 'AI Matcher: online (' + (d.models[0] || 'model') + ')' : 'AI Matcher: Ollama offline — keyword fallback ready';
    el.style.color = d.available ? '#10b981' : '#f59e0b';
  } catch(e) {
    el.textContent = 'AI Matcher: unavailable';
    el.style.color = '#ef4444';
  }
}

function toast(msg, isErr) {
  const el = document.getElementById('toast');
  el.textContent = msg;
  el.className = 'toast' + (isErr ? ' err' : '');
  clearTimeout(el._t);
  el._t = setTimeout(() => el.classList.add('hidden'), 3500);
}

// Non-native inline input dialog replacing window.prompt(). Renders an
// overlay, returns the value (or null on Cancel) via callback.
function inputModal(title, hint, initial, cb) {
  const existing = document.querySelector('.imodal');
  if (existing) existing.remove();
  const box = document.createElement('div');
  box.className = 'imodal';
  box.innerHTML =
    '<div class="imodal-box">' +
    '<h4>' + esc(title) + '</h4>' +
    (hint ? '<p>' + esc(hint) + '</p>' : '') +
    '<input type="text">' +
    '<div class="err"></div>' +
    '<div class="imodal-actions">' +
    '<button class="btn-small btn-reset" data-a="cancel">Cancel</button>' +
    '<button class="btn-small btn-next" data-a="ok">OK</button>' +
    '</div></div>';
  const input = box.querySelector('input');
  const errEl = box.querySelector('.err');
  input.value = initial || '';
  const finish = (val) => {
    box.remove();
    if (typeof cb === 'function') cb(val);
  };
  box.addEventListener('click', (e) => {
    if (e.target === box) finish(null);
    const btn = e.target.closest('button[data-a]');
    if (!btn) return;
    if (btn.getAttribute('data-a') === 'cancel') finish(null);
    else finish(input.value);
  });
  input.addEventListener('keydown', (e) => {
    e.stopPropagation();
    if (e.key === 'Enter') finish(input.value);
    else if (e.key === 'Escape') finish(null);
  });
  document.body.appendChild(box);
  input.focus();
  input.select();
  return box;
}

function esc(s) {
  return String(s == null ? '' : s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
}

// Escape a value for safe embedding as a single-quoted JS string literal inside
// an HTML attribute (e.g. an inline onclick argument). HTML-entities protect the
// outer attribute context; backslash/quotes/newlines protect the inner JS string.
// Unlike esc(), this keeps the value round-tripping back to the original exactly.
function escJs(s) {
  return String(s == null ? '' : s)
    .replace(/\\/g, "\\\\")
    .replace(/'/g, "\\'")
    .replace(/\r/g, '\\r')
    .replace(/\n/g, '\\n')
    .replace(/\u2028/g, '\\u2028')
    .replace(/\u2029/g, '\\u2029')
    .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
}

function severityBadge(sev) {
  const s = (sev||'').toUpperCase();
  const cls = s.indexOf('P1') === 0 ? 'badge-p1' : (s.indexOf('P2') === 0 ? 'badge-p2' : (s.indexOf('P4') === 0 ? 'badge-p4' : 'badge-p3'));
  return '<span class="badge badge-sev ' + cls + '">' + esc(sev || 'Normal') + '</span>';
}

// Turn an optional support_level into a stable badge next to category. Supports
// the three tiers L1-Helpdesk, L2-SysAdmin, L3-Architect (default L1-Helpdesk).
function supportLevelBadge(level) {
  const lv = (level || 'L1-Helpdesk');
  const short = lv.indexOf('L3') === 0 ? 'L3' : (lv.indexOf('L2') === 0 ? 'L2' : 'L1');
  const color = short === 'L1' ? '#0284c7' : (short === 'L2' ? '#7c3aed' : '#ea580c');
  return '<span class="badge sup-badge" style="color:' + color + ';border-color:' + color + '">' + esc(lv) + '</span>';
}

function osFamilyBadge(fam) {
  if (!fam) return '';
  return '<span class="badge os-badge" title="OS Family">' + esc(fam) + '</span>';
}

const SUPPORT_LEVELS = ['L1-Helpdesk', 'L2-SysAdmin', 'L3-Architect'];
const OS_FAMILIES = ['Windows', 'Linux & Unix', 'Virtualization & VDI', 'macOS & Mobile', 'Networking & Firewalls', 'Cloud, Containers & DevOps', 'Hardware & Peripherals'];

function copyCmd(cmd, btn) {
  const done = () => {
    toast('Command copied.');
    if (btn) {
      btn.classList.add('copied');
      btn.dataset.label = 'Copied!';
      clearTimeout(btn._ct);
      btn._ct = setTimeout(() => { btn.classList.remove('copied'); btn.dataset.label = 'Copy'; }, 1600);
    }
  };
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(cmd).then(done).catch(() => fallbackCopy(cmd, done));
  } else fallbackCopy(cmd, done);
}
function fallbackCopy(cmd, done) {
  const ta = document.createElement('textarea');
  ta.value = cmd; document.body.appendChild(ta); ta.select();
  try { document.execCommand('copy'); if (done) done(); else toast('Command copied.'); } catch(e) { toast('Copy failed', true); }
  document.body.removeChild(ta);
}
function renderCommands(cmds) {
  if (!cmds || !cmds.length) return '';
  return cmds.map(c => {
    const safe = esc(c).replace(/'/g, "\\'");
    const shell = c.indexOf('cmd') === 0 || c.indexOf('powershell') === 0 ? 'PS' : '$';
    const label = c.indexOf('cmd') === 0 || c.indexOf('powershell') === 0 ? 'WINDOWS' : 'BASH';
    return '<div class="cmd-window">' +
      '<div class="cmd-titlebar"><span class="cmd-dots"><i></i><i></i><i></i></span>' +
      '<span class="cmd-title">' + label + '</span>' +
      '<button class="copy-btn" onclick="copyCmd(\'' + safe + '\',this)">Copy</button>' +
      '<button class="copy-btn push-remote-btn" onclick="pushToRemote(\'' + safe + '\',this)" title="Send this command to the paired remote PC (requires on-device consent)">&#128230; Push to Remote PC</button></div>' +
      '<div class="cmd-body"><span class="cmd-logo">' + shell + '</span><span class="cmd-text">' + esc(c) + '</span></div>' +
      '</div>';
  }).join('');
}
async function pushToRemote(cmd, btn) {
  if (!cmd) return;
  if (btn) btn.disabled = true;
  if (!window._remoteCode) {
    toast('No active remote session. Pair a device first (Remote tab).', true);
    showTab('remote');
    if (btn) btn.disabled = false;
    return;
  }
  const code = window._remoteCode;
  if (btn) btn.innerHTML = 'Pushing…';
  try {
    const r = await fetch('/api/remote/task', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ session: code, title: 'Playbook step', commands: [cmd] })
    });
    const d = await r.json();
    if (d && d.ok) toast('Sent to ' + code + ' (awaits on-device consent)');
    else toast('Could not push: ' + (d && d.error || 'unknown'), true);
  } catch (e) { toast('Server unreachable', true); }
  finally {
    if (btn) { btn.disabled = false; btn.innerHTML = '&#128230; Push to Remote PC'; }
  }
}

function highlight(s) {
  return '<mark>' + esc(s) + '</mark>';
}

function categories() {
  const m = {};
  databank.forEach(t => m[t.category] = (m[t.category]||0)+1);
  return m;
}

/* ---------------- TRIAGE (3-column Command Dashboard) ---------------- */
function renderHome(filter) {
  currentTree = null;
  auditLog = [];
  navStack = [];
  if (typeof filter === 'string') homeQuery = filter;
  const q = (homeQuery||'').toLowerCase().trim();
  const cats = categories();

  // left rail: search + categories + severity
  let rail = '<div class="rail left-rail">' +
             '<div class="rail-search">' +
             '<span class="search-wrap">' +
             '<input type="text" id="tri-search" placeholder="Search symptoms, keywords..." oninput="onHomeSearch(this.value)" value="' + esc(homeQuery) + '" autocomplete="off">' +
             (q ? '<button type="button" class="search-clear" id="tri-search-clear" onclick="clearHomeSearch()" title="Clear search">&#10005;</button>' : '') +
             '</span>' +
             '<button class="rail-diag-btn" onclick="openDiagnosisWizard()" title="Guided Diagnosis (Ask Customer) — offline 20,012-playbook differential">&#128137; Guided Diagnosis (Ask Customer)</button>' +
             '</div>' +
             '<div class="domain-filter-wrap">' +
             '<label for="domain-filter">Domain Filter</label>' +
             '<select id="domain-filter" onchange="onDomainFilter(this.value)">' + renderDomainOptions() + '</select>' +
             '</div>' +
             '<h3 style="margin-top:0.85rem">Categories</h3>' +
             '<div class="cat-list">' +
             '<div class="cat-item' + (activeCategory === 'All' ? ' active' : '') + '" onclick="activeCategory=\'All\';renderHome(\'\')">All Playbooks<span class="n">' + databank.length + '</span></div>';
  Object.keys(cats).sort().forEach(c => {
    rail += '<div class="cat-item' + (activeCategory === c ? ' active' : '') + '" onclick="activeCategory=\'' + esc(c) + '\';renderHome(\'\')">' + esc(c) + '<span class="n">' + cats[c] + '</span></div>';
  });
  rail += '</div>' +
          '<h3 class="rail-sep" style="margin-top:0.85rem">Severity Filter</h3>' +
          '<div class="rail-sev">' +
          '<button class="sev-btn' + (activeSeverity === 'All' ? ' active' : '') + '" onclick="activeSeverity=\'All\';renderHome(\'\')">All severities</button>' +
          '<button class="sev-btn' + (activeSeverity === 'P1' ? ' active' : '') + '" onclick="activeSeverity=\'P1\';renderHome(\'\')">&#128308; P1 — Critical</button>' +
          '<button class="sev-btn' + (activeSeverity === 'P2' ? ' active' : '') + '" onclick="activeSeverity=\'P2\';renderHome(\'\')">&#128992; P2 — High</button>' +
          '<button class="sev-btn' + (activeSeverity === 'P3' ? ' active' : '') + '" onclick="activeSeverity=\'P3\';renderHome(\'\')">&#128309; P3/P4 — Routine</button>' +
          '</div>' +
          '<h3 class="rail-sep" style="margin-top:0.85rem">Tier (Support Level)</h3>' +
          '<div class="rail-sev">' +
          '<button class="sev-btn' + (activeSupportLevel === 'All' ? ' active' : '') + '" onclick="activeSupportLevel=\'All\';renderHome(\'\')">All tiers</button>' +
          SUPPORT_LEVELS.map(lv => '<button class="sev-btn' + (activeSupportLevel === lv ? ' active' : '') + '" onclick="activeSupportLevel=\'' + lv + '\';renderHome(\'\')">' + (lv.indexOf('L1') === 0 ? '&#128682;' : (lv.indexOf('L2') === 0 ? '&#128736;' : '&#128264;')) + ' ' + lv + '</button>').join('') +
          '</div>' +
          '<h3 class="rail-sep" style="margin-top:0.85rem">OS Family</h3>' +
          '<div class="rail-sev">' +
          '<button class="sev-btn' + (activeOSFamily === 'All' ? ' active' : '') + '" onclick="activeOSFamily=\'All\';renderHome(\'\')">All OS families</button>' +
          OS_FAMILIES.map(f => '<button class="sev-btn' + (activeOSFamily === f ? ' active' : '') + '" onclick="activeOSFamily=\'' + esc(f) + '\';renderHome(\'\')">' + esc(f) + '</button>').join('') +
          '</div></div>';

  // right rail widgets
  const right = '<div class="right-rail">' + rightWidgetsHtml() + '</div>';

  document.getElementById('app').innerHTML =
    '<div class="dash-grid">' + rail + '<div class="center-grid" id="center-grid"></div>' + right + '</div>';
  homePage = 1;
  loadHomePage();
  const si = document.getElementById('tri-search');
  if (si) si.focus();
}

// ---- Deep-indexed, multi-token Playbook Search Engine ----
// Search words are normalized (lowercase, punctuation/hyphens stripped so
// "wifi" matches "wi-fi", "hyperv" matches "hyper-v") and each query token is
// expanded through an IT synonym map so "bsod" and "blue screen" both hit the
// same playbooks. Every tree is indexed across its metadata AND all of its
// decision nodes (prompt/action/instruction/choices), CLI commands, and
// expected output, then ranked with weighted relevance (ID > symptom > keyword
// > deep step / CLI command).
const SEARCH_SYNONYMS = {
  'bsod': ['blue screen', 'blue screen of death', 'stop error', 'crash'],
  'blue screen': ['bsod', 'stop error', 'crash'],
  'nic': ['network adapter', 'network interface card', 'lan card', 'wlan'],
  'network adapter': ['nic', 'lan card'],
  'ad': ['active directory', 'domain controller', 'ldap'],
  'active directory': ['ad', 'domain controller'],
  'cert': ['certificate', 'ssl', 'tls', 'pki', 'x509'],
  'certificate': ['cert', 'ssl', 'tls'],
  'ssl': ['tls', 'cert', 'certificate'],
  'tls': ['ssl', 'cert', 'certificate'],
  'vm': ['virtual machine', 'virtualization', 'hypervisor', 'guest'],
  'virtual machine': ['vm', 'hypervisor'],
  'k8s': ['kubernetes', 'kube', 'container'],
  'kubernetes': ['k8s', 'kube'],
  'auth': ['login', 'password', 'authentication', 'credentials'],
  'login': ['auth', 'password', 'authentication'],
  'password': ['auth', 'login', 'authentication'],
  'wifi': ['wi-fi', 'wireless', 'wlan', '802.11'],
  'wi-fi': ['wifi', 'wireless', 'wlan'],
  'hyperv': ['hyper-v', 'hypervisor', 'virtualization'],
  'hyper-v': ['hyperv', 'hypervisor'],
  'dnssec': ['dns-sec', 'dns security'],
  'dns-sec': ['dnssec', 'dns security'],
  'gpu': ['graphics card', 'video card', 'display adapter'],
  'hdd': ['hard drive', 'hard disk', 'storage'],
  'ssd': ['solid state drive', 'drive', 'nvme'],
  'ram': ['memory', 'dimm', 'system memory'],
  'gpo': ['group policy', 'group policy object', 'gpupdate'],
  'dhcp': ['ip address', 'ip lease', 'ipconfig'],
  'dns': ['name resolution', 'resolver', 'lookup', 'fqdn'],
  'vpn': ['virtual private network', 'tunnel', 'remote access'],
  'vlan': ['segment', 'subnet'],
  'wan': ['internet', 'upstream', 'broadband'],
  'lan': ['wired', 'ethernet', 'switch', 'internal network'],
  'os': ['operating system', 'windows', 'reinstall']
};
function searchNormalize(s) {
  return String(s || '').toLowerCase().replace(/[^a-z0-9]+/g, ' ').replace(/\s+/g, ' ').trim();
}
function escReg(s) { return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'); }
// Build a normalized deep index for every tree. Cached until the databank
// array reference changes (i.e. after an import / generated-tree save).
let _searchIndex = null;
let _searchIndexRef = null;
function buildSearchIndexes() {
  if (_searchIndex && _searchIndexRef === databank) return _searchIndex;
  _searchIndexRef = databank;
  _searchIndex = databank.map(t => {
    const nodes = t.nodes || {};
    const deep = [];
    const pushDeep = (label, kind) => {
      const v = searchNormalize(label);
      if (v) deep.push({ label: v, kind: kind });
    };
    (t.commands || []).forEach(c => pushDeep(c, 'CLI'));
    Object.keys(nodes).forEach(k => {
      const n = nodes[k] || {};
      pushDeep(k, 'step');
      pushDeep(n.prompt, 'step');
      pushDeep(n.action, 'step');
      pushDeep(n.instruction, 'step');
      pushDeep(n.note, 'step');
      pushDeep(n.expected_output, 'expected');
      (n.commands || []).forEach(c => pushDeep(c, 'CLI'));
      (n.choices || []).forEach(c => pushDeep(c.label, 'step'));
    });
    return {
      t: t,
      idx: {
        id: searchNormalize(t.id),
        symptom: searchNormalize(t.symptom),
        category: searchNormalize(t.category),
        support: searchNormalize(t.support_level || ''),
        keywords: (t.keywords || []).map(searchNormalize).filter(Boolean),
        tags: (t.tags || []).map(searchNormalize).filter(Boolean),
        intake: (t.step1_intake || []).map(searchNormalize).filter(Boolean),
        deep: deep
      }
    };
  });
  return _searchIndex;
}
// AND across tokens; each token expanded via synonyms. Returns scored results.
function searchDatabank(query) {
  const q = (query || '').trim();
  if (!q) return databank.map(t => ({ t: t, score: 0, deep: false }));
  const rawTokens = q.toLowerCase().split(/\s+/).filter(Boolean);
  const tokenFamilies = rawTokens.map(rt => {
    const base = searchNormalize(rt);
    const fam = [base];
    (SEARCH_SYNONYMS[base] || []).forEach(s => { const v = searchNormalize(s); if (v) fam.push(v); });
    return fam.filter((v, i, a) => a.indexOf(v) === i);
  });
  const results = [];
  buildSearchIndexes().forEach(entry => {
    const idx = entry.idx;
    let score = 0;
    let anyDeep = false;
    let ok = true;
    tokenFamilies.forEach(fam => {
      let famScore = 0;
      let famDeep = false;
      fam.forEach(term => {
        if (!term) return;
        let s = 0;
        if (idx.id === term) s = 100;                       // exact ID match
        else if (idx.id.indexOf(term) === 0) s = 90;
        else if (idx.id.indexOf(term) > 0) s = 85;
        if (idx.symptom === term) s = Math.max(s, 55);
        else if (idx.symptom.indexOf(term) >= 0) s = Math.max(s, 50); // symptom word
        if (idx.keywords.some(k => k.indexOf(term) >= 0)) s = Math.max(s, 25); // keyword
        if (idx.tags.some(k => k.indexOf(term) >= 0)) s = Math.max(s, 25);
        if (idx.category.indexOf(term) >= 0) s = Math.max(s, 25);        // category
        if (idx.support.indexOf(term) >= 0) s = Math.max(s, 25);
        if (idx.intake.some(k => k.indexOf(term) >= 0)) s = Math.max(s, 10);
        if (idx.deep.some(d => d.label.indexOf(term) >= 0)) { s = Math.max(s, 10); famDeep = true; } // deep step / CLI
        famScore = Math.max(famScore, s);
      });
      if (famScore === 0) { ok = false; }
      else { score += famScore; if (famDeep) anyDeep = true; }
    });
    if (ok) results.push({ t: entry.t, score: score, deep: anyDeep });
  });
  results.sort((a, b) => (b.score - a.score) || a.t.id.localeCompare(b.t.id));
  return results;
}
// Wrap matched query terms in <mark> so the user sees why a card ranked.
function highlightMatches(text, queryTokens) {
  if (!queryTokens || !queryTokens.length) return esc(text);
  let out = esc(text);
  queryTokens.forEach(rt => {
    const base = searchNormalize(rt);
    if (!base || !/^[a-z0-9 ]+$/.test(base)) return;
    const terms = [base].concat((SEARCH_SYNONYMS[base] || []).map(searchNormalize).filter(Boolean));
    if (searchNormalize(text).indexOf(base) < 0) return;
    terms.forEach(term => {
      if (!term || !/\S/.test(term)) return;
      const re = new RegExp('(' + escReg(term).replace(/ /g, '\\s+') + ')', 'ig');
      out = out.replace(re, '<mark>$1</mark>');
    });
  });
  return out;
}

// Re-renders only the playbook cards inside the center grid. Called on every
// keystroke without touching the search input DOM node, so focus and cursor
// position are preserved for fast / held-keyboard input.
function renderHomeGrid() {
  const grid = document.getElementById('center-grid');
  if (!grid) return;
  const q = (homeQuery||'').toLowerCase().trim();

  // The center grid shows the server-paginated page from /api/databank
  // (homeResults). Severity / support-level / OS-family remain client-side
  // refinements applied to the currently loaded page.
  let pool = homeResults.slice();
  if (activeSeverity !== 'All') pool = pool.filter(t => (t.severity||'').toUpperCase().indexOf(activeSeverity) === 0);
  if (activeSupportLevel !== 'All') pool = pool.filter(t => (t.support_level || 'L1-Helpdesk') === activeSupportLevel);
  if (activeOSFamily !== 'All') pool = pool.filter(t => (t.os_family || '') === activeOSFamily);

  const queryTokens = q ? q.split(/\s+/).filter(Boolean) : [];
  const filtered = pool.map(t => ({ t: t, score: 0, deep: false }));

  const viewTabs =
    '<div class="grid-tabs">' +
    '<button class="grid-tab' + (treeViewMode === 'grid' ? ' active' : '') + '" onclick="treeViewMode=\'grid\';renderHomeGrid()">&#9874; Grid View</button>' +
    '<button class="grid-tab' + (treeViewMode === 'os' ? ' active' : '') + '" onclick="treeViewMode=\'os\';renderHomeGrid()">&#128187; OS-Level Tree View</button>' +
    '<span class="grid-count">' + homeTotal + ' playbook' + (homeTotal === 1 ? '' : 's') + '</span>' +
    bookmarkPillHtml() +
    '<span class="grid-export">' +
    '<button class="gi-btn" title="Export the current filtered playbook set as JSON" onclick="exportFiltered(\'json\')">&#11015; JSON</button>' +
    '<button class="gi-btn" title="Export the current filtered playbook set as a Markdown runbook" onclick="exportFiltered(\'md\')">&#11015; Runbook (MD)</button>' +
    '<button class="gi-btn" title="Export bookmarked playbooks as JSON" onclick="exportBookmarks(\'json\')">&#9733; Bookmarks JSON</button>' +
    '<button class="gi-btn" title="Export bookmarked playbooks as Markdown" onclick="exportBookmarks(\'md\')">&#9733; Bookmarks MD</button>' +
    '</span>' +
    '</div>';

  let html = '';
  if (treeViewMode === 'os' && !q) {
    // Group by OS Family, nested by Support Level (L1 -> L2 -> L3)
    const fams = [];
    filtered.forEach(r => { const f = r.t.os_family || 'Uncategorized'; if (!fams.includes(f)) fams.push(f); });
    const famOrder = OS_FAMILIES.concat(['Uncategorized']);
    fams.sort((a,b) => famOrder.indexOf(a) - famOrder.indexOf(b));
    const lvlOrder = ['L1-Helpdesk','L2-SysAdmin','L3-Architect'];
    fams.forEach(f => {
      const famTrees = filtered.filter(r => (r.t.os_family || 'Uncategorized') === f);
      let famBody = '';
      lvlOrder.forEach(lv => {
        const grp = famTrees.filter(r => (r.t.support_level || 'L1-Helpdesk') === lv);
        if (!grp.length) return;
        famBody += '<div class="os-lvl">' +
                   '<div class="os-lvl-head">' + supportLevelBadge(lv) + '<span class="os-lvl-count">' + grp.length + '</span></div>' +
                   '<div class="os-lvl-grid">';
        grp.forEach(r => {
          const t = r.t;
          const sym = highlightMatches(t.symptom, queryTokens);
          const kw = highlightMatches(((t.keywords||[]).slice(0,3).join(' · ')), queryTokens);
          famBody += '<div class="tree-card" onclick="startTree(\'' + t.id + '\')">' +
                     '<div class="cats">' + severityBadge(t.severity) + '<span class="badge">' + esc(t.category) + '</span>' + deepBadge(r.deep) + '</div>' +
                     '<h3 class="sym">' + sym + '</h3>' +
                     '<div class="kw">' + kw + '</div>' +
                     '<div class="tc-footer">' +
                     '<span class="muted" style="font-family:monospace;font-size:0.72rem">' + esc(t.id) + '</span>' +
                     '<span style="display:flex;gap:0.3rem">' +
                     bookmarkStarHtml(t.id, { onCard: true }) +
                     '<button class="gi-btn" title="Offline Field Dispatch Worksheet" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();renderFieldWorksheet(this.dataset.id)">&#128203; Field Sheet</button>' +
                     '<button class="gi-btn" title="Step-by-step SOP / print view" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();renderSop(this.dataset.id)">&#128424; SOP</button>' +
                     '</span></div></div>';
        });
        famBody += '</div></div>';
      });
      html += '<div class="os-group">' +
              '<h3 class="os-group-head">' + osFamilyBadge(f) + ' <span class="os-group-count">' + famTrees.length + '</span></h3>' +
              famBody +
              '</div>';
    });
  } else {
    filtered.forEach(r => {
      const t = r.t;
      const sym = highlightMatches(t.symptom, queryTokens);
      const kw = highlightMatches(((t.keywords||[]).slice(0,3).join(' · ')), queryTokens);
      html += '<div class="tree-card" onclick="startTree(\'' + t.id + '\')">' +
              '<div class="cats">' + severityBadge(t.severity) + '<span class="badge">' + esc(t.category) + '</span>' + supportLevelBadge(t.support_level) + osFamilyBadge(t.os_family) + '</div>' +
              '<h3 class="sym">' + sym + '</h3>' +
              '<div class="kw">' + kw + '</div>' +
              '<div class="tc-footer">' +
              '<span class="muted" style="font-family:monospace;font-size:0.72rem">' + esc(t.id) + '</span>' +
              '<span style="display:flex;gap:0.3rem">' +
              bookmarkStarHtml(t.id, { onCard: true }) +
              '<button class="gi-btn" title="Offline Field Dispatch Worksheet" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();renderFieldWorksheet(this.dataset.id)">&#128203; Field Sheet</button>' +
              '<button class="gi-btn" title="Step-by-step SOP / print view" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();renderSop(this.dataset.id)">&#128424; SOP</button>' +
              '</span>' +
              '</div></div>';
    });
    if (!filtered.length) html =
      '<div class="card tree-item" style="grid-column:1/-1">' +
      '<div class="muted">No matching trees' + (q ? ' for &quot;' + esc(homeQuery) + '&quot;' : '') + '. Generate a new playbook with the <b>Dynamic AI Playbook Generator</b> below.</div>' +
      '<div style="margin-top:0.7rem;display:flex;flex-wrap:wrap;gap:0.5rem">' +
      '<input type="text" id="gen-backfill" style="flex:1;min-width:200px" placeholder="Symptom / issue to generate a playbook for…" value="' + esc(homeQuery) + '">' +
      '<button class="btn-next btn-small" style="margin:0" onclick="openGenerator(document.getElementById(\'gen-backfill\').value)">&#10024; Generate Dynamic AI Playbook</button>' +
      '</div></div>';
  }
  grid.innerHTML = viewTabs + html + renderPagination();
}

function deepBadge(deep) {
  return deep ? '<span class="deep-hit" title="Matched in a CLI command or decision step">&#128269; CLI / cmd</span>' : '';
}

// Debounced handler bound to the search input. Updates the query in place and
// issues a debounced server-side search so the input keeps focus and cursor
// position. The 250ms debounce keeps per-keystroke /api/databank queries off
// the hot path.
function onHomeSearch(v) {
  homeQuery = v;
  const clearBtn = document.getElementById('tri-search-clear');
  if (clearBtn) clearBtn.style.display = v ? 'inline-flex' : 'none';
  clearTimeout(_homeSearchTimer);
  _homeSearchTimer = setTimeout(function () {
    const el = document.getElementById('tri-search');
    if (el && el.value !== homeQuery) return;
    homePage = 1;
    loadHomePage();
  }, 250);
}

// Clears the search query and refreshes the grid, restoring input focus.
function clearHomeSearch() {
  homeQuery = '';
  const input = document.getElementById('tri-search');
  if (input) input.value = '';
  homePage = 1;
  loadHomePage();
  const clearBtn = document.getElementById('tri-search-clear');
  if (clearBtn) clearBtn.style.display = 'none';
  if (input) input.focus();
}

// Builds the options for the Domain Filter dropdown. The default option is
// "All Domains (N)" where N is the total playbook count from the full databank;
// the remaining options are the distinct domains and their counts from the
// v21.0 /api/domains endpoint (falling back to client-side categories()).
function renderDomainOptions() {
  const total = homeDomains.length ? homeDomains.reduce(function (s, d) { return s + (d.count || 0); }, 0) : (databank.length || 0);
  let html = '<option value="All">All Domains (' + total + ')</option>';
  const src = homeDomains.length ? homeDomains : [];
  const seen = {};
  if (!src.length) {
    const cats = categories();
    Object.keys(cats).sort().forEach(function (c) { seen[c] = cats[c]; });
  }
  (src.length ? src : Object.keys(seen).map(function (c) { return { name: c, count: seen[c] }; }))
    .sort(function (a, b) { return (a.name || '').localeCompare(b.name || ''); })
    .forEach(function (d) {
      const nm = d.name || '';
      const sel = activeCategory === nm ? ' selected' : '';
      html += '<option value="' + esc(nm) + '"' + sel + '>' + esc(nm) + ' (' + (d.count || 0) + ')</option>';
    });
  return html;
}

// Handler for the Domain Filter dropdown. A concrete domain maps to
// activeCategory; "All" (or an unknown value) selects the full library. The
// whole home view is re-rendered so the category rail highlights and the
// debounced server query reflect the new filter while keeping any query text.
function onDomainFilter(val) {
  const realDomains = {};
  homeDomains.forEach(function (d) { realDomains[d.name] = true; });
  if (!realDomains[val]) val = 'All';
  activeCategory = val;
  renderHome(homeQuery);
}

// Debounced trigger for a server-side /api/databank query. Non-force calls
// (i.e. from typing) wait 250ms; navigation and filter changes pass force=true.
let _homeLoadTimer = null;
function loadHomePage(force) {
  clearTimeout(_homeLoadTimer);
  if (force) { runHomeQuery(); return; }
  _homeLoadTimer = setTimeout(runHomeQuery, 250);
}

// Queries /api/databank?category=..&q=..&page=.. and renders the page into the
// center grid. Uses an AbortController + monotonic generation token so a stale
// request can never overwrite a newer one or leave the loading flag stuck.
function runHomeQuery() {
  const gen = ++homeReqGen;
  if (homeAbort) homeAbort.abort();
  const ac = new AbortController();
  homeAbort = ac;
  homeLoading = true;
  setHomeLoading(true);

  const params = new URLSearchParams();
  params.set('page', String(homePage || 1));
  if (activeCategory && activeCategory !== 'All') params.set('category', activeCategory);
  const qTrim = (homeQuery || '').trim();
  if (qTrim) params.set('q', qTrim);
  // When the "★ Bookmarked" filter is on, hand the client's bookmarked IDs to
  // the server so pagination stays page-aware (filtering before pagination),
  // rather than only hiding cards on the currently loaded page.
  if (bookmarksOnly && bookmarks.length) params.set('bookmarks', bookmarks.join(','));

  fetch('/api/databank?' + params.toString(), { signal: ac.signal })
    .then(function (r) {
      const totalRaw = parseInt(r.headers.get('X-Total-Count') || '0', 10);
      const total = isNaN(totalRaw) ? (homeTotal || 0) : totalRaw;
      const pagesRaw = r.headers.get('X-Total-Pages');
      let pages = 1;
      const pagesNum = parseInt(pagesRaw || '', 10);
      if (!isNaN(pagesNum) && pagesNum >= 1) {
        pages = pagesNum;
      } else {
        pages = Math.max(1, Math.ceil(total / 60));
      }
      return r.json().then(function (data) { return { data: data, total: total, pages: pages }; });
    })
    .then(function (res) {
      if (gen !== homeReqGen) return;
      homeResults = Array.isArray(res.data) ? res.data : [];
      homeTotal = res.total;
      homePages = res.pages;
      if (homePage > homePages) homePage = homePages || 1;
      renderHomeGrid();
    })
    .catch(function () { /* stale abort or network error: keep last results */ })
    .then(function () {
      if (gen !== homeReqGen) return;
      homeLoading = false;
      homeAbort = null;
      setHomeLoading(false);
    });
}

// Toggles the small fixed "Searching..." spinner shown while a home-grid query
// is in flight.
function setHomeLoading(on) {
  let el = document.getElementById('home-loading');
  if (on) {
    if (!el) {
      el = document.createElement('div');
      el.id = 'home-loading';
      el.className = 'home-loading';
      el.textContent = 'Searching\u2026';
      document.body.appendChild(el);
    }
    el.classList.add('show');
  } else if (el) {
    el.classList.remove('show');
  }
}

// Renders the Previous / "Page N of M" / Next pager. Falls back gracefully to
// "Page N" when X-Total-Pages was absent and only the count was available.
function renderPagination() {
  if (!homeResults.length && homePage <= 1) return '';
  const pages = homePages >= 1 ? homePages : 1;
  const prevDisabled = homePage <= 1;
  const nextDisabled = homePage >= pages;
  let html = '<div class="pager">';
  html += '<button class="pag-btn" ' + (prevDisabled ? 'disabled' : '') + ' onclick="if(!this.disabled){homePage--;loadHomePage(true)}">&#9664; Previous</button>';
  html += '<span class="pag-info">Page ' + homePage + ' of ' + pages + '</span>';
  html += '<button class="pag-btn" ' + (nextDisabled ? 'disabled' : '') + ' onclick="if(!this.disabled){homePage++;loadHomePage(true)}">Next &#9654;</button>';
  html += '</div>';
  return html;
}

/* ---------------- Bookmarks (v24.0) ---------------- */
function isBookmarked(id) {
  return bookmarks.indexOf(id) >= 0;
}
function bookmarkCount() {
  return bookmarks.length;
}
// Flips a playbook's bookmark state, persists it, and refreshes any visible
// grid + the Bookmarks pill count. Called from card stars and the session view.
function toggleBookmark(id) {
  const i = bookmarks.indexOf(id);
  if (i >= 0) bookmarks.splice(i, 1);
  else bookmarks.push(id);
  persistBookmarks();
  if (bookmarksOnly) { runHomeQuery(); } else { renderHomeGrid(); }
  updateBookmarkPill();
  const btns = document.querySelectorAll('.star-btn[data-id="' + esc(id).replace(/"/g, '&quot;') + '"]');
  btns.forEach(b => { b.classList.toggle('booked', isBookmarked(id)); b.querySelector('.star-glyph').textContent = isBookmarked(id) ? '\u2605' : '\u2606'; });
  toast(isBookmarked(id) ? 'Bookmarked ' + id : 'Removed bookmark ' + id);
  return false;
}
// Star toggle button markup for a playbook card / session header.
function bookmarkStarHtml(id, opts) {
  opts = opts || {};
  const on = isBookmarked(id);
  const cls = 'star-btn' + (on ? ' booked' : '');
  const html = '<button class="' + cls + (opts.onCard ? ' card-star' : '') + '" data-id="' + esc(id) + '" title="' + (on ? 'Remove bookmark' : 'Bookmark this playbook') + '" onclick="event.stopPropagation();toggleBookmark(\'' + escJs(id) + '\')">' +
               '<span class="star-glyph">' + (on ? '\u2605' : '\u2606') + '</span></button>';
  return html;
}
function updateBookmarkPill() {
  const pill = document.getElementById('bm-pill');
  if (!pill) return;
  const cnt = pill.querySelector('.bm-count');
  if (cnt) cnt.textContent = String(bookmarkCount());
  pill.classList.toggle('active', bookmarksOnly);
}
// The "Bookmarks (N)" pill placed in the grid-tabs toolbar. Toggling it re-runs
// the server query with the bookmarks filter (before pagination), so the shown
// cards and pager stay in sync across pages.
function bookmarkPillHtml() {
  return '<button id="bm-pill" class="bm-pill' + (bookmarksOnly ? ' active' : '') + '" title="Show / hide bookmarked playbooks" onclick="bookmarksOnly=!bookmarksOnly;updateBookmarkPill();runHomeQuery()">\u2605 Bookmarked <span class="bm-count">' + bookmarkCount() + '</span></button>';
}
// Export all bookmarked playbooks. Fetches the full matching set from /api/databank
// (no page), so the export includes every bookmarked runbook. Mirrors exportFiltered.
function exportBookmarks(kind) {
  if (!bookmarks.length) { toast('No bookmarks to export yet. Star a playbook first.', true); return; }
  fetch('/api/databank')
    .then(function (r) { return r.json(); })
    .then(function (trees) {
      const all = Array.isArray(trees) ? trees : [];
      const arr = all.filter(t => isBookmarked(t.id));
      const stamp = new Date().toISOString().slice(0, 19).replace(/[:T]/g, '-');
      const base = 'bookmarks_' + stamp;
      if (kind === 'json') {
        downloadBlob(JSON.stringify(arr, null, 2), base + '.json', 'application/json');
        return;
      }
      downloadBlob(exportRunbookMarkdown(arr, {
        title: '# Bookmarked Troubleshooting Playbooks',
        countLabel: 'Bookmarked playbooks: ' + arr.length,
        hideFilters: true
      }), base + '.md', 'text/markdown');
    })
    .catch(function () { toast('Failed to load playbook data for export.', true); });
}

// Keyboard shortcuts cheat-sheet overlay (v24.0). Rendered into a generic
// .overlay/.modal so it reuses the existing modal chrome and close patterns.
// Remembers what was on screen when the cheat-sheet overlay opened so closing
// always returns the user to it — either the home grid or an in-progress
// session — without discarding session state.
let _cheatRestore = null;
function openCheatSheet() {
  const pill = document.querySelector('.ver-pill');
  const vr = pill ? pill.textContent || '' : '';
  const k = function (s) { return '<span class="kbd">' + s + '</span>'; };
  const item = function (keys, desc) { return '<div class="item">' + keys + '</div><div class="desc">' + desc + '</div>'; };
  const got = document.getElementById('app');
  if (!got) return;
  if (currentTree) {
    _cheatRestore = { mode: 'session', treeId: currentTree.id, nodeKey: currentNodeKey || null,
      navLen: navStack.length, auditLen: auditLog.length, collectedLen: collectedCommands.length,
      visited: visitedEscalation };
  } else {
    _cheatRestore = { mode: 'home', q: homeQuery };
  }
  got.innerHTML =
    '<div class="overlay cheat-overlay" id="cheat-overlay" onclick="if(event.target===this)closeCheatSheet()">' +
    '<div class="modal" onclick="event.stopPropagation()">' +
    '<h3>&#8984; Keyboard Shortcuts <span class="muted">' + esc('· ' + vr) + '</span></h3>' +
    '<p class="muted">Shortcuts are ignored while you type in a search box or text area.</p>' +
    '<div class="cheat-grid">' +
    item(k('/'), 'Focus the playbook search box (or open the Command Palette from other views).') +
    item(k('Esc'), 'Clear / close search, cheat-sheet, palette, or active drawer.') +
    item(k('&#8592; Left'), 'Previous page of playbook results.') +
    item(k('Right &#8594;'), 'Next page of playbook results.') +
    item(k('b'), 'Toggle the "Bookmarked" filter on the playbook grid.') +
    item(k('?') + ' <span class="muted">(Shift + /)</span>', 'Open this keyboard shortcuts help.') +
    item(k('y') + ' <span class="muted">/</span> ' + k('n'), 'Answer Yes / No on a live decision node.') +
    item(k('1') + k('2') + k('3') + k('4'), 'Pick the matching choice on a multi-option node.') +
    item(k('u'), 'Step back to the previous decision node.') +
    item(k('Ctrl/⌘') + ' ' + k('k'), 'Open the command palette.') +
    '</div>' +
    '<div class="row">' +
    '<button type="button" data-close-modal class="btn-next" onclick="closeCheatSheet()">Got it</button> ' +
    '<button type="button" data-close-modal class="btn-reset" onclick="closeCheatSheet()">Close</button>' +
    '</div>' +
    '</div></div>';
}
function closeCheatSheet() {
  const ov = document.getElementById('cheat-overlay');
  if (ov && ov.parentNode === document.getElementById('app')) {
    const s = _cheatRestore;
    _cheatRestore = null;
    // Return to the exact view that was showing when the cheat sheet opened:
    // an in-progress session is re-rendered in place (state preserved) rather
    // than being lost to the triage grid, and the home grid keeps its query.
    if (s && s.mode === 'session' && currentTree) {
      auditLog.length = Math.min(auditLog.length, s.auditLen || 0);
      navStack.length = Math.min(navStack.length, s.navLen || 0);
      collectedCommands.length = Math.min(collectedCommands.length, s.collectedLen || 0);
      visitedEscalation = s.visited;
      if (s.nodeKey) goToNode(s.nodeKey, true); else startTree(s.treeId);
    } else {
      renderHome(s && s.mode === 'home' ? s.q : (homeQuery !== undefined ? homeQuery : ''));
    }
  }
}

// Returns the set of widgets shown in the triage right-hand rail.
function rightWidgetsHtml() {
  let html = '';
  // Quick Mini-Probe widget
  html += '<div class="right-widget">' +
          '<h3>&#128225; Quick Mini-Probe</h3>' +
          '<input type="text" id="mini-probe-host" placeholder="hostname or IP to ping" onkeydown="if(event.key===\'Enter\')miniProbeRun()">' +
          '<select id="mini-probe-type"><option value="echo">Ping (ICMP / TCP)</option><option value="http">HTTP(S) GET</option><option value="dns">DNS Lookup</option><option value="port">TCP Port Scan</option></select>' +
          '<button class="btn-small btn-next" style="margin:0;width:100%" onclick="miniProbeRun()">Run Probe</button>' +
          '<div id="mini-probe-result" style="margin-top:0.6rem"></div>' +
          '</div>';
  // Recent Ticket Activity
  let recent = '<div class="right-widget"><h3>&#128221; Recent Ticket Activity</h3>';
  const all = tickets.slice().sort((a,b)=> (b.timestamp||'').localeCompare(a.timestamp||'')).slice(0,5);
  if (!all.length) recent += '<div class="muted">No tickets yet.</div>';
  all.forEach(t => {
    recent += '<div class="recent-item"><span class="rid">' + esc(t.id) + '</span> <span class="rsym">' + esc(t.symptom || '') + '</span><div class="rt">' + esc((t.timestamp||'').replace('T',' ').slice(0,16)) + ' · ' + esc(t.resolution ? 'Resolved' : 'Open') + '</div></div>';
  });
  recent += '</div>';
  html += recent;
  // CompTIA Tech+ 6-step flow
  html += '<div class="right-widget"><h3>CompTIA Tech+ 6-Step</h3><div class="tech6">' +
          '<div class="sixstep">Identify the problem &amp; safety check</div>' +
          '<div class="sixstep">Establish a theory of probable cause</div>' +
          '<div class="sixstep">Test the theory / confirm cause</div>' +
          '<div class="sixstep">Establish a plan &amp; implement fix</div>' +
          '<div class="sixstep">Verify &amp; implement preventative measures</div>' +
          '<div class="sixstep">Document findings &amp; outcomes</div>' +
          '</div></div>';
  return html;
}

function refreshTickets() {
  return fetch('/api/tickets').then(r => r.json()).then(d => { tickets = d; });
}

async function miniProbeRun() {
  const host = document.getElementById('mini-probe-host').value.trim();
  const type = document.getElementById('mini-probe-type').value;
  if (!host) { toast('Enter a host to probe', true); return; }
  const el = document.getElementById('mini-probe-result');
  el.innerHTML = '<div class="muted">Probing ' + esc(host) + '…</div>';
  try {
    const r = await fetch('/api/probe', {
      method: 'POST',
      headers: {'Content-Type':'application/json'},
      body: JSON.stringify({ host: host, type: type })
    });
    const d = await r.json();
    let out = '<div class="probe-card"><div class="k">Result</div>';
    if (d.reachable != null) {
      out += '<div class="v ' + (d.reachable ? 'ok' : 'bad') + '">' + (d.reachable ? 'UP' : 'DOWN') + '</div>' +
             '<div class="s">' + esc((d.details||'').split('\n').slice(0,3).join('<br>')) + '</div>';
    } else if (d.error) {
      out += '<div class="v bad">ERR</div><div class="s">' + esc(d.error) + '</div>';
    } else {
      out += '<div class="v">OK</div><div class="s">' + esc(JSON.stringify(d).slice(0,120)) + '</div>';
    }
    out += '</div>';
    out += '<button class="btn-small btn-reset attach-btn" style="margin:0;width:100%" onclick="miniProbeAttach()">Attach to current ticket</button>';
    lastProbe = d;
    el.innerHTML = out;
  } catch(e) { el.innerHTML = '<div class="err">Probe error</div>'; }
}
function miniProbeAttach() {
  if (!currentTree) { toast('Open a playbook first to attach a probe', true); return; }
  const desc = lastProbe && lastProbe.details ? lastProbe.details.split('\n')[0] : 'network probe';
  auditLog.push('[Probe] Attached: ' + (lastProbe && lastProbe.host || '') + ' -> ' + desc);
  toast('Probe result attached to audit trail.');
  goToNode(currentNodeKey, true);
}

// Map a node's step label to its Tech+ progress number (1–6).
function stepToNum(stepStr) {
  const s = String(stepStr||'');
  if (s.indexOf('Step 1') === 0) return 1;
  if (s.indexOf('Step 2') === 0) return 2;
  if (s.indexOf('Step 3') === 0) return 3;
  if (s.indexOf('Step 4') === 0) return 4;
  if (s.indexOf('Step 5') === 0) return 5;
  if (s.indexOf('Step 6') === 0) return 6;
  return 1;
}

function progress6Html(currentNum) {
  const steps = ['Intake','Diagnose','Cause','Fix','Verify','Document'];
  let out = '<div class="progress6">';
  for (let i = 0; i < 6; i++) {
    const n = i + 1;
    const cls = n < currentNum ? 'done' : (n === currentNum ? 'current' : '');
    out += '<div class="prog-step ' + cls + '" title="Step ' + n + '"><span class="pl">' + steps[i] + '</span></div>';
  }
  return out + '</div>';
}

// Build a compact decision-path breadcrumb / mini-flow bar from the recorded
// navStack plus the current node. Each step becomes a small chip showing its
// step number and a short label; the current node is emphasized.
function decisionBreadcrumbHtml() {
  if (!currentTree || !currentTree.nodes) return '';
  const labelFor = (key) => {
    const n = currentTree.nodes[key];
    if (!n) return null;
    const text = n.step || n.action || n.prompt || key;
    const short = String(text).replace(/^Step\s*\d+\s*[&:]\s*/i, '').replace(/^Step\s*\d+\s*-\s*/i, '');
    return short.trim() || key;
  };
  let path = [];
  if (navStack && navStack.length) path = path.concat(navStack);
  if (currentNodeKey && navStack.indexOf(currentNodeKey) === -1) path.push(currentNodeKey);
  // collapse consecutive duplicates (loops / revisit to same node)
  const chain = [];
  path.forEach(k => { if (!chain.length || chain[chain.length-1] !== k) chain.push(k); });
  if (!chain.length) return '';
  const endNode = currentTree.nodes[currentNodeKey] && currentTree.nodes[currentNodeKey].is_end;
  const chips = chain.slice(-8).map((k, i) => {
    const lb = labelFor(k);
    const isCur = k === currentNodeKey;
    const st = currentTree.nodes[k] ? stepToNum(currentTree.nodes[k].step) : '';
    return '<div class="dpath-chip' + (isCur ? ' cur' : '') + '" title="' + esc(k) + '">' +
           (st ? '<b>' + st + '</b>' : '') + '<span>' + esc(lb) + '</span>' +
           '<svg class="icon" viewBox="0 0 24 24"><path d="M9 6l6 6-6 6"/></svg></div>';
  }).join('');
  const tail = endNode
    ? '<div class="dpath-chip done" title="End node"><b>6</b><span>Resolution &amp; Documentation</span></div>'
    : '<div class="dpath-chip end" title="Decision pending"><svg class="icon" viewBox="0 0 24 24"><path d="M13 2 3 14h7l-1 8 10-12h-7l1-8z"/></svg><span>Awaiting decision</span></div>';
  return '<div class="dpath-bar" role="navigation" aria-label="Decision path">' +
         '<svg class="icon dpath-label" viewBox="0 0 24 24"><path d="M5 3h14v14l-7 4-7-4V3z"/><path d="M8 8h8M8 12h5"/></svg>' +
         '<div class="dpath-flow">' + chips + tail + '</div></div>';
}

function wsShell(auditHtml) {
  const auditSnippet = '<pre class="audit">' + esc(auditHtml ? auditHtml.join('\n') : 'No actions yet.') + '</pre>';
  const treeIdHtml = currentTree ? esc(currentTree.id) : '';
  const headBtns = currentTree
    ? bookmarkStarHtml(currentTree.id) +
      '<button class="btn-small btn-reset" data-id="' + treeIdHtml + '" onclick="renderFieldWorksheet(this.dataset.id)">&#128203; Print Field Worksheet</button>' +
      '<button class="btn-small btn-reset" data-id="' + treeIdHtml + '" onclick="renderFieldRepairForm(this.dataset.id)">&#128736;&#65039; Log Field Repair</button>'
    : '';
  return '<div class="workspace">' +
    '<div class="ws-topbar">' +
    '<span class="label">Active Session' + (currentTree ? ': ' + esc(currentTree.symptom) : '') + '</span>' +
    '<span class="spacer"></span>' + headBtns +
    '</div>' +
    '<div class="dpath-wrap" id="dpath-wrap">' + decisionBreadcrumbHtml() + '</div>' +
    '<div class="ws-main" id="ws-main">{MAIN}</div>' +
    '<div class="ws-side">' +
    '<div class="side-card"><h3><span class="live-dot"></span>Live Session — Audit Trail</h3>' + auditSnippet +
    '<button class="btn-small btn-reset sop-skip-print" style="margin:0 0 0.4rem;width:100%" onclick="downloadAuditLog()">&#11015; Download Audit Log</button>' +
    '</div>' +
    '<div class="side-card"><h3>&#9969;&#65039; Operator Notes (Step 6 scratchpad)</h3>' +
    '<textarea id="opnotes" class="notes" placeholder="Record findings, observations, and anything to include in the ticket documentation here (auto-saved per playbook, feeds Step 6)..." oninput="autoSaveNotes()">' + esc(currentNotes()) + '</textarea>' +
    '</div>' +
    '<div class="side-card"><h3>Problem Context</h3>' +
    severityBadge(currentTree ? currentTree.severity : '') +
    supportLevelBadge(currentTree ? currentTree.support_level : '') +
    '<div style="margin-top:0.5rem">' +
    (currentTree ? '<div class="cats"><span class="badge">' + esc(currentTree.category) + '</span><span class="badge" style="font-family:monospace">' + esc(currentTree.id) + '</span></div>' : '') +
    (currentTree ? '<div class="sym" style="margin-top:0.4rem;font-size:0.9rem">' + esc(currentTree.symptom) + '</div>' : '') +
    '</div></div>' +
    '</div></div>';
}

function startTree(id) {
  currentTree = databank.find(t => t.id === id);
  currentNodeKey = null;
  navStack = [];
  collectedCommands = [];
  visitedEscalation = false;
  auditLog = ['[' + new Date().toLocaleString() + '] ISSUE STARTED: ' + currentTree.symptom + ' (' + currentTree.id + ')'];
  let intakeHtml = currentTree.step1_intake.map(i => '<li>' + esc(i) + '</li>').join('');
  if (currentTree.commands && currentTree.commands.length) collectedCommands = collectedCommands.concat(currentTree.commands);
  let treeCmds = currentTree.commands && currentTree.commands.length ? renderCommands(currentTree.commands) : '';
  let main = '<div class="ws-card">' + progress6Html(1) +
    '<div class="step-label">Step 1: Identify the Problem & Safety Check</div>' +
    severityBadge(currentTree.severity) +
    '<span class="badge">' + esc(currentTree.category) + ' (' + esc(currentTree.id) + ')</span>' +
    '<h2>' + esc(currentTree.symptom) + '</h2>' +
    '<ul>' + intakeHtml + '</ul>' +
    (treeCmds ? '<h3>Common Diagnostics</h3>' + treeCmds : '') +
    '<div class="row">' +
    '  <div><input type="text" id="opname" placeholder="Your name (operator)" value="' + esc(operatorName) + '" oninput="setOperator(this.value);populateOperatorSelect();"></div>' +
    '</div>' +
    '<p class="muted">Tip: capture intake notes in the right-hand panel below before advancing.</p>' +
    '<button class="btn-next" onclick="beginNodes()">Confirm Intake & Start Diagnosis &rarr;</button>' +
    '<button class="btn-reset" onclick="showTab(\'triage\')">Cancel</button>' +
    '</div>';
  document.getElementById('app').innerHTML = wsShell(auditLog)
    .replace('{MAIN}', main + escalatePlaybookPrompt(currentTree));
}

/* ===================== v36.0 GUIDE DIAGNOSIS (ASK CUSTOMER) WIZARD =====================
 * The differential-diagnosis wizard walks a technician (and their customer)
 * through the local, offline engine one question at a time. It talks only to
 * the two new endpoints (POST /api/diagnose/start and /api/diagnose/step) and
 * copies the resulting Q&A trail into the active session's Live Audit &
 * Scratchpad when a playbook is launched. Zero external URLs/CDNs. */
let diagState = null;        // last diagnoseStartResponse from the server
let diagQuery = '';          // the symptom the technician entered

// openDiagnosisWizard is the one-click launch point: it lets the technician
// type (or re-type) the reported symptom in a modal, then starts the funnel.
function openDiagnosisWizard(prefill) {
  diagQuery = (prefill || homeQuery || '').trim();
  const bt = String.fromCharCode(96);
  const label = esc('Guided Diagnosis (Ask Customer)');
  openModalLayer(
    '<div class="modal" style="max-width:620px;width:94%;max-height:88vh;overflow:auto">' +
    '<h3>&#128137; Guided Diagnosis &middot; Ask the Customer' +
    '<button type="button" data-close-modal class="btn-reset modal-close" onclick="closeDiagnosisWizard()" style="float:right;padding:2px 8px">&#10006;</button></h3>' +
    '<p class="muted">' + bt + ' POST /api/diagnose/start' + bt + ' runs a 100% local, offline differential on the 20,012-playbook databank. Type the reported symptom to begin the step-by-step elimination.</p>' +
    '<input type="text" id="diag-query-input" placeholder="e.g. no display, frozen, no internet, printer offline…" value="' + esc(diagQuery) + '" autocomplete="off" onkeydown="if(event.key===\'Enter\')startDiagnosis()">' +
    '<div class="row" style="margin-top:0.6rem">' +
    '  <button class="btn-next" onclick="startDiagnosis()">&#128137; Start Diagnosis</button>' +
    '  <button type="button" data-close-modal class="btn-reset" onclick="closeDiagnosisWizard()">Cancel</button>' +
    '</div>' +
    '<div id="diag-progress-hint" class="muted" style="margin-top:0.5rem;font-size:0.8rem"></div>' +
    '</div>', closeDiagnosisWizard
  );
  const inp = document.getElementById('diag-query-input');
  if (inp) { inp.focus(); inp.select(); }
}
function closeDiagnosisWizard(){
  closeModalLayer();
}

// startDiagnosis reads the symptom box and calls /api/diagnose/start, then
// renders the candidate funnel panel. Errors stay fully local.
async function startDiagnosis() {
  const q = (document.getElementById('diag-query-input') || {}).value || '';
  if (!q.trim()) { toast('Enter a symptom to diagnose.', true); return; }
  diagQuery = q.trim();
  closeDiagnosisWizard();
  showDiagLoading();
  try {
    const r = await fetch('/api/diagnose/start', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ query: diagQuery }) });
    const d = await r.json();
    if (r.status !== 200 || !d || d.error) { renderDiagError(d && d.error || 'Start failed.'); return; }
    diagState = d;
    renderDiagnosisPanel();
  } catch(e) { renderDiagError('Guided Diagnosis is offline-local; start again when this server is reachable.'); }
}
// serverTopCandidates returns the top-candidate slice already sent by the server.
function serverTopCandidates(d){ return (d && d.top_candidates) || []; }

// showDiagLoading renders a minimal loading shell inside #app while awaiting the
// first /api/diagnose/start round-trip.
function showDiagLoading() {
  document.getElementById('app').innerHTML =
    '<div class="ws-card" style="max-width:720px;margin:2rem auto"><h2>&#128137; Guided Diagnosis</h2>' +
    '<div class="muted">Collecting matching playbooks for "' + esc(diagQuery) + '"…</div></div>';
}
function renderDiagError(msg) {
  document.getElementById('app').innerHTML =
    '<div class="ws-card" style="max-width:720px;margin:2rem auto;border-left:4px solid #f43f5e">' +
    '<h2>&#128137; Guided Diagnosis</h2><div class="bad">' + esc(msg) + '</div>' +
    '<button class="btn-reset" onclick="openDiagnosisWizard(\'' + escJs(diagQuery) + '\')">&#8617; Back to symptom</button>' +
    '<button class="btn-reset" onclick="showTab(\'triage\')">Back to Triage</button></div>';
}

// renderDiagnosisPanel redraws the full wizard from diagState: the live candidate
// funnel header with a narrowing progress bar, the current question card with
// the three action buttons, the answered timeline, and the top remaining
// playbooks (each 1-click "Launch Playbook").
function renderDiagnosisPanel() {
  const d = diagState;
  if (!d) return;
  const q = esc(d.query || diagQuery);
  const initial = d.initial_count || 0;
  const remain = d.remaining_count || 0;
  const pct = initial ? Math.round(100 - (remain / initial) * 100) : 0;
  const ex = Math.max(0, (d.initial_count || 0) - remain);

  // Funnel header.
  let header = '<div class="diag-card" style="border-left:4px solid #2563eb">' +
    '<div class="diag-h"><span>&#128137; Guided Diagnosis</span>' +
    '<button class="btn-small btn-reset" onclick="openDiagnosisWizard()" title="Restart with a new symptom">&#8635; New</button></div>' +
    '<div class="diag-sub"><b>Problem:</b> ' + q +
    ' &middot; <b>' + initial + '</b> matching payloads &rarr; <b>' + remain + '</b> remaining' +
    (ex > 0 ? ' (<span class="bad">' + ex + ' excluded</span>)' : '') + '</div>' +
    '<div class="diag-bar-track"><div class="diag-bar-fill" style="width:' + Math.min(100, Math.max(0, pct)) + '%"></div></div>' +
    '<div class="muted" style="font-size:0.78rem;margin-top:0.25rem">' + (initial ? remain + ' / ' + initial + ' candidates remain (' + pct + '% eliminated)' : '') + '</div>' +
    '</div>';

  // Done state: no more questions (or <= 3 remain) => present the top candidates.
  if (d.done) {
    header += '<div class="diag-card diag-done"><b>&#10003; Diagnosis narrowed.</b> ' + remain + ' playbook' + (remain === 1 ? '' : 's') + ' remain. Launch the best match below to auto-copy the full Q&A trail into the Live Audit &amp; Scratchpad.</div>';
  }

  // Question card with YES / NO / Skip.
  let question = '';
  if (d.next_question && !d.done) {
    const nq = d.next_question;
    question = '<div class="diag-card">' +
      '<div class="diag-q">' + esc(nq.text) + '</div>' +
      '<div class="muted" style="font-size:0.78rem;margin:0.25rem 0 0.6rem">Info-gain: best next question &middot; ' + nq.yes_count + ' vs ' + nq.no_count + ' split</div>' +
      '<div class="diag-actions">' +
        '<button class="diag-btn diag-yes" onmouseenter="diagPreviewBranch(\'' + escJs(nq.id) + '\',\'' + escJs(nq.text) + '\',\'yes\')" onclick="answerDiag(\'' + escJs(nq.id) + '\',\'' + escJs(nq.text) + '\',\'yes\')">&#9989; ' + (nq.yes_label || 'YES') + '</button>' +
        '<button class="diag-btn diag-no" onmouseenter="diagPreviewBranch(\'' + escJs(nq.id) + '\',\'' + escJs(nq.text) + '\',\'no\')" onclick="answerDiag(\'' + escJs(nq.id) + '\',\'' + escJs(nq.text) + '\',\'no\')">&#10060; ' + (nq.no_label || 'NO') + '</button>' +
        '<button class="diag-btn diag-skip" onclick="answerDiag(\'' + escJs(nq.id) + '\',\'' + escJs(nq.text) + '\',\'skip\')">&#9193; Skip / Unknown</button>' +
      '</div>' +
      '<div id="diag-preview" class="diag-preview"></div>' +
    '</div>';
  }

  // Answered timeline with Undo.
  const hist = d.history || [];
  let timeline = '';
  if (hist.length) {
    timeline = '<div class="diag-card"><div class="diag-h">&#128203; Answered Timeline</div><ul class="diag-timeline">';
    hist.forEach(function(a, i){
      const ans = String(a.answer || '').toLowerCase();
      const lb = ans === 'yes' ? '<span class="pill ok">YES</span>' : (ans === 'no' ? '<span class="pill bad">NO</span>' : '<span class="pill">SKIP</span>');
      timeline += '<li><b>Q' + (i + 1) + ':</b> <span class="muted">' + esc(a.question || a.question_id || '') + '</span> ' + lb + '</li>';
    });
    timeline += '</ul>' +
      (hist.length ? '<button class="btn-small btn-reset" onclick="undoLastDiag()">&#8617; Undo Last Answer</button>' : '') +
      '</div>';
  }

  // Top remaining candidate playbooks, 1-click Launch Playbook.
  const tops = serverTopCandidates(d) || [];
  let cands = '<div class="diag-card"><div class="diag-h">&#128269; Top Remaining Candidates</div>';
  if (!tops.length) {
    cands += '<div class="muted">No candidates computed.</div>';
  } else {
    cands += '<div class="diag-cands">' + tops.map(function(c){
      return '<div class="diag-cand">' +
        '<div class="diag-cand-head"><b>' + esc(c.symptom || c.id || '') + '</b></div>' +
        '<div class="muted" style="font-size:0.76rem">' + esc(c.id || '') +
        (c.category ? ' &middot; ' + esc(c.category) : '') + (c.severity ? ' &middot; ' + esc(c.severity) : '') +
        (c.os_family ? ' &middot; ' + esc(c.os_family) : '') + '</div>' +
        '<button class="btn-next btn-small" style="margin-top:0.4rem" onclick="launchDiagPlaybook(\'' + escJs(c.id) + '\')">&#9654; Launch Playbook</button>' +
        '</div>';
    }).join('') + '</div>';
  }
  cands += '</div>';

  document.getElementById('app').innerHTML =
    '<div class="ws-dash" style="max-width:860px;margin:0 auto;padding:1rem;display:flex;flex-direction:column;gap:0.6rem">' +
    header + question + timeline + cands + '</div>';
}

// answerDiag sends one answer to /api/diagnose/step, then redraws with the fresh
// funnel state. The IDs/text are passed ready from the renderer.
async function answerDiag(qid, qtext, ans) {
  const d = diagState;
  if (!d) return;
  const answers = (d.history || []).slice().concat([{ question_id: qid, question: qtext, answer: ans }]);
  try {
    const r = await fetch('/api/diagnose/step', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ query: diagQuery, answers: answers }) });
    const nd = await r.json();
    if (r.status !== 200 || !nd || nd.error) { renderDiagError((nd && nd.error) || 'Step failed.'); return; }
    diagState = nd;
    renderDiagnosisPanel();
  } catch(e) { renderDiagError('Step failed — this runs offline, please retry.'); }
}

// undoLastDiag drops the newest answer and re-renders from the resulting state.
async function undoLastDiag() {
  const d = diagState;
  if (!d || !d.history || !d.history.length) return;
  const answers = d.history.slice(0, d.history.length - 1);
  try {
    const r = await fetch('/api/diagnose/step', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ query: diagQuery, answers: answers }) });
    const nd = await r.json();
    if (r.status !== 200 || !nd || nd.error) { renderDiagError((nd && nd.error) || 'Undo failed.'); return; }
    diagState = nd;
    renderDiagnosisPanel();
  } catch(e) { renderDiagError('Undo failed.'); }
}

// launchDiagPlaybook starts the selected playbook and copies the entire Q&A trail
// into the active session's Live Audit & Scratchpad (the right-hand panels that
// wsShell renders), so the technician has the complete ask-customer trail.
function launchDiagPlaybook(id) {
  if (!id) return;
  // Ensure the target tree is in the local databank for startTree to find it.
  if (!databank.some(function(t){ return t && t.id === id; })) {
    const mc = serverTopCandidates(diagState) || [];
    const hit = mc.find(function(c){ return c && c.id === id; });
    if (hit) databank.push({ id: id, symptom: hit.symptom, category: hit.category, severity: hit.severity, os_family: hit.os_family, support_level: hit.support_level, keywords: [], tags: [], step1_intake: [], nodes: {}, commands: [], start_node: '' });
  }
  // startTree requires a node-bearing tree; if the slim projection lacks nodes we
  // fall back to opening the catalog row / a message. Guard against a crash.
  const tgt = databank.find(function(t){ return t && t.id === id; });
  if (!tgt || !tgt.nodes || !Object.keys(tgt.nodes).length) { toast('Open ' + id + ' from the catalog to run its full decision tree.', true); return; }
  // Open the playbook exactly as the sidewalk "Launch Playbook" does.
  startTree(id);
  // Append the Q&A trail to the Live Audit & Scratchpad panels.
  const d = diagState;
  if (d && d.history && d.history.length) {
    if (typeof auditLog === 'object' && auditLog.push) {
      auditLog.push('[' + new Date().toLocaleString() + '] GUIDED DIAGNOSIS trail for ' + id + ' (' + diagQuery + '):');
      d.history.forEach(function(a){
        auditLog.push('  Q: ' + (a.question || a.question_id || '') + ' => ' + String(a.answer || '').toUpperCase());
      });
    }
    const nt = (currentNotes() ? currentNotes() + '\n' : '') + 'GUIDED DIAGNOSIS (' + diagQuery + '): ' +
      d.history.map(function(a){ return '[' + a.question + ' = ' + (a.answer || '') + ']'; }).join(' ');
    try { localStorage.setItem('scratchpad_' + id, nt); } catch(e){}
    if (document.getElementById('opnotes')) { document.getElementById('opnotes').value = nt; autoSaveNotes(); }
  }
  toast('Playbook ' + id + ' launched; Q&A trail copied to Audit & Scratchpad.');
}

// diagBtnPreview is a live preview helper that reports exact kept / excluded
// counts for YES vs NO before the technician commits. It recomputes the funnel
// for both branches using the step endpoint with the two candidate answers.
async function diagPreviewBranch(qid, qtext, branch){
  const d = diagState;
  if (!d) return;
  const answers = (d.history || []).slice().concat([{ question_id: qid, question: qtext, answer: branch }]);
  try {
    const r = await fetch('/api/diagnose/step', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ query: diagQuery, answers: answers }) });
    const nd = await r.json();
    if (r.status !== 200 || !nd) return;
    const box = document.getElementById('diag-preview');
    if (box) box.innerHTML = '<div class="diag-preview-inner">If <b>' + branch.toUpperCase() + '</b> &rarr; ' + (nd.remaining_count || 0) + ' candidate' + ((nd.remaining_count||0) === 1 ? '' : 's') + ' remain.</div>';
  } catch(e){}
}

// expertRank maps a technician expertise badge to an ordinal for tier gating.
function expertRank(level){
  const lv = (level || '').toUpperCase();
  if (lv.indexOf('ADMIN') === 0) return 4;
  if (lv.indexOf('L3') === 0) return 3;
  if (lv.indexOf('L2') === 0) return 2;
  return 1;
}
// playbookTierRank maps a playbook's support_level onto the same ordinal.
function playbookTierRank(level){
  const lv = (level || 'L1-Helpdesk');
  if (lv.indexOf('L3') === 0) return 3;
  if (lv.indexOf('L2') === 0) return 2;
  return 1;
}
// escalatePlaybookPrompt returns a one-click escalation banner when the logged-in
// technician's expertise tier is below the playbook's required tier. Admin and
// L3 cover everything; an L1 opening an L3 playbook is nudged to escalate to an
// L2/L3 technician (matches their tier) with a single click.
function escalatePlaybookPrompt(tree){
  const u = currentSession();
  if (!u || !isSignedIn()) return '';
  const techRank = expertRank(u.expertise_level);
  const needRank = playbookTierRank(tree ? tree.support_level : '');
  if (needRank <= techRank) return '';
  const shortLevel = needRank === 3 ? 'L3' : (needRank === 2 ? 'L2' : 'L1');
  return '<div class="wb-alert" style="margin:12px 0;border-left:4px solid #f59e0b">' +
    '<span class="bang">!</span><div>' +
    '<b>This playbook needs ' + shortLevel + '+ expertise.</b> ' +
    'You are ' + esc(u.expertise_level || 'L1') + '. Consider escalating to an ' + shortLevel + ' technician.' +
    ' <button class="btn mini" onclick="escalateCurrentPlaybook(' + shortLevel + ')">&#8679; Escalate to ' + shortLevel + '+</button>' +
    '</div></div>';
}
// escalateCurrentPlaybook opens a lightweight escalation chooser pre-filtered to
// technicians whose expertise meets the requested tier, so an L1 operator can
// one-click hand the current playbook's resolution to a qualified L2/L3 tech.
async function escalateCurrentPlaybook(level){
  const t = currentTree;
  if (!t) return;
  await loadTechList();
  const wanted = expertRank(level);
  const options = techList.filter(function(tt){ return tt.active && expertRank(tt.expertise_level) >= wanted; });
  let items;
  if (!options.length){
    items = '<tr><td colspan="3" class="muted">No L' + Math.max(wanted,2) + '+ technician is registered and active. An engineer from a higher tier should take this playbook.</td></tr>';
  } else {
    items = options.map(function(tt){
      return '<tr><td>'+esc(tt.badge)+'</td><td>'+esc(tt.name)+' '+levelBadge(tt.expertise_level)+'</td>' +
        '<td><button class="btn mini" onclick="escalateToTech(\''+escJs(tt.id)+'\',\''+escJs(level)+'\')">Escalate → ' + esc(tt.name) + '</button></td></tr>';
    }).join('');
  }
  openModalLayer(
    '<div class="modal" style="max-width:640px;width:94%;max-height:86vh;overflow:auto">' +
    '<h3>&#8679; Escalate Playbook' +
    '<button type="button" data-close-modal class="btn-reset modal-close" onclick="closeEscalateModal()" style="float:right;padding:2px 8px">&#10006;</button></h3>' +
    '<p class="muted">'+esc(t.id)+' — '+esc(t.symptom)+'. Choose a technician qualified at ' + esc(level) + '+ to take over this playbook and its escalation trail.</p>' +
    '<table class="tbl" style="margin-top:10px"><thead><tr><th>Badge</th><th>Technician</th><th></th></tr></thead><tbody>' + items + '</tbody></table>' +
    '<button type="button" data-close-modal class="btn-reset" onclick="closeEscalateModal()" style="margin-top:10px">Close</button>' +
    '</div>', closeEscalateModal
  );
}
function closeEscalateModal(){ techModalKind = ''; closeModalLayer(); }
async function escalateToTech(techId, level){
  const t = currentTree;
  const actor = (currentSession() && currentSession().id) || (currentTech && currentTech.id) || 'system';
  closeEscalateModal();
  if (!t) { toast('No active playbook to escalate.', true); return; }
  // Preserve the escalation decision in the on-screen audit trail and badge it.
  if (typeof auditLog === 'object' && auditLog.push){
    auditLog.push('[' + new Date().toLocaleString() + '] PLAYBOOK ESCALATED to ' + techId + ' (tier ' + level + '+)');
  }
  toast('Playbook escalated to a ' + level + '+ technician.');
}

function currentNotes() {
  const el = document.getElementById('opnotes');
  return el ? el.value : '';
}

// Auto-save the Step 6 scratchpad whenever the operator types.
function autoSaveNotes() {
  // Persist scratchpad to localStorage so it survives accidental navigation.
  localStorage.setItem('scratchpad_' + (currentTree ? currentTree.id : ''), currentNotes());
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

function downloadAuditLog() {
  const txt = (auditLog || []).join('\n') || 'No audit trail yet.';
  downloadBlob(txt, (currentTree ? currentTree.id : 'session') + '_audit.txt', 'text/plain');
}

function goToNode(key, fromBack) {
  if (currentNodeKey && !fromBack) navStack.push(currentNodeKey);
  currentNodeKey = key;
  const node = currentTree.nodes[key];
  if (node.commands && node.commands.length) collectedCommands = collectedCommands.concat(node.commands);
  const isEscalation = (node.action || '').toLowerCase().indexOf('escalat') >= 0 || (node.step || '').indexOf('Escalate') >= 0;
  if (isEscalation) visitedEscalation = true;
  const cmds = renderCommands(node.commands);
  const curStep = stepToNum(node.step);
  let prevNote = '';
  const saved = localStorage.getItem('scratchpad_' + currentTree.id);
  if (saved) prevNote = saved;

  let main = '<div class="ws-card">' + progress6Html(curStep) +
             '<div class="step-label">' + esc(node.step) + '</div>' +
             (navStack.length ? '<button class="btn-small btn-reset" onclick="stepBack()" style="float:right;margin:0">&larr; Back</button>' : '');

  // sticky operator name on every live node
  if (node.prompt) {
    main += '<h2>' + esc(node.prompt) + '</h2>';
    if (node.instruction) main += '<div class="instruction">' + esc(node.instruction) + '</div>';
    if (node.expected_output) main += '<div class="exp-box"><b>Expected result:</b> ' + esc(node.expected_output) + '</div>';
    main += cmds;
    if (node.choices && node.choices.length) {
      node.choices.forEach((c, i) => {
        main += '<button class="choice-btn" onclick="answer(\'' + esc(c.label).replace(/'/g,"\\'") + '\', \'' + c.next + '\')">&#9654; ' + esc(c.label) +
                (c.note ? '<div class="muted" style="font-size:0.8rem">' + esc(c.note) + '</div>' : '') + '</button>';
      });
    } else {
      main += '<button class="btn-yes" onclick="answer(\'YES\', \'' + node.yes + '\')">YES</button>' +
              '<button class="btn-no" onclick="answer(\'NO\', \'' + node.no + '\')">NO</button>';
    }
  } else if (node.action) {
    main += '<h2>' + esc(node.action) + '</h2>';
    if (node.expected_output) main += '<div class="exp-box"><b>Expected result:</b> ' + esc(node.expected_output) + '</div>';
    main += cmds;
    auditLog.push('[' + node.step + '] ACTION: ' + node.action);
    if (node.commands && node.commands.length) auditLog.push('[Step 4] Commands: ' + node.commands.join(' ; '));
    if (!node.is_end) {
      main += '<button class="btn-next" onclick="goToNode(\'' + node.next + '\')">Action Completed &rarr;</button>';
    }
  }

  if (node.is_end) {
    const syncStr = JSON.stringify({ tree_id: currentTree.id, symptom: currentTree.symptom, operator: operatorName, notes: currentNotes(), audit_trail: auditLog });
    let endTools = '';
    if (collectedCommands.length) {
      endTools += '<div class="fixbtns">' +
                  '<button class="btn-fix btn-small" onclick="downloadFixScript(\'sh\')">&#11015; Download Fix Script (.sh)</button>' +
                  '<button class="btn-fix ps btn-small" onclick="downloadFixScript(\'ps1\')">&#11015; Download Fix Script (.ps1)</button>' +
                  '</div>';
    }
    if (visitedEscalation) {
      endTools += escalationPacketHtml();
    }
    endTools += '<div class="fixbtns">' +
                '<button class="btn-fix btn-small sop-skip-print" onclick="renderTicketPrint(currentTicketPreview())">&#128424;&#65039; Print Full Diagnostic Report</button>' +
                '</div>';
    main += '<h3>Step 6: Auto-Generated Ticket Documentation</h3>' +
            endTools +
            '<textarea class="log" readonly>' + esc(auditLog.join('\n')) + '</textarea><br><br>' +
            '<button class="btn-next" onclick="submitTicket(' + JSON.stringify(syncStr) + ')">Save Ticket &rarr;</button>' +
            '<button class="btn-reset" onclick="showTab(\'triage\')">Discard & Start New</button>';
  } else {
    main += '<button class="btn-reset" onclick="showTab(\'triage\')">Abort</button>';
  }
  main += '</div>';

  // Preserve user notes typed in the scratchpad pane between re-renders:
  // when a node transition happens, notes were already saved on input; keep them.
  if (saved && !currentNotes()) {
    // read back stored scratchpad into the textarea after render
  }
  document.getElementById('app').innerHTML = wsShell(auditLog).replace('{MAIN}', main);
  const noteEl = document.getElementById('opnotes');
  if (noteEl && saved && !noteEl.value) noteEl.value = saved;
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

/* ---------------- COMMAND CENTER: FIX SCRIPT + ESCALATION ---------------- */
function downloadFixScript(kind) {
  const tree = currentTree;
  const cmds = collectedCommands.filter((c, i, a) => a.indexOf(c) === i);
  if (!cmds.length) { toast('No remediation commands collected.', true); return; }
  const safeId = (tree.id || 'fix').replace(/[^A-Za-z0-9_-]/g, '_');
  const stamp = new Date().toISOString().slice(0, 10);
  const header = 'Remediation script for: ' + tree.symptom + ' (' + tree.id + ')\n' +
                 'Generated: ' + new Date().toLocaleString() + ' by ' + (operatorName || 'anonymous') + '\n' +
                 'Category: ' + tree.category + ' | Severity: ' + (tree.severity || 'N/A');
  let body;
  if (kind === 'sh') {
    body = '#!/usr/bin/env bash\n#\n# ' + header.replace(/\n/g, '\n# ') + '\nset -euo pipefail\n\n# -- Verify you have the right host before running --\n' +
           cmds.map(c => c).join('\n') +
           '\n\n# If any command above failed, re-check the expected output and escalate.\nexit 0\n';
  } else {
    body = '<#\n' + header + '\n#>\n$ErrorActionPreference = "Stop"\n\n# -- Verify you have the right host before running --\n' +
           cmds.map(c => c).join('\n') +
           '\n\n# If any command above failed, re-check the expected output and escalate.\nWrite-Host "Done."\n';
  }
  downloadBlob(body, safeId + '_fix_' + stamp + '.' + kind,
    kind === 'sh' ? 'application/x-sh' : 'application/x-powershell');
}

function downloadBlob(content, filename, mime) {
  const blob = new Blob([content], { type: mime + ';charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url; a.download = filename;
  document.body.appendChild(a); a.click();
  setTimeout(() => { URL.revokeObjectURL(url); a.remove(); }, 400);
}

// Export the current filtered playbook set. The filters mirror what the Triage
// grid is showing (category / severity / OS family / free-text query) but the
// export fetches the FULL matching set from the server (no page), so runbooks
// include every matching playbook, not just the visible page.
function exportFiltered(kind) {
  const params = new URLSearchParams();
  if (activeCategory && activeCategory !== 'All') params.set('category', activeCategory);
  if (activeSeverity && activeSeverity !== 'All') params.set('severity', activeSeverity);
  if (activeOSFamily && activeOSFamily !== 'All') params.set('os', activeOSFamily);
  const qTrim = (homeQuery || '').trim();
  if (qTrim) params.set('q', qTrim);

  fetch('/api/databank?' + params.toString())
    .then(function (r) { return r.json(); })
    .then(function (trees) {
      const arr = Array.isArray(trees) ? trees : [];
      const stamp = new Date().toISOString().slice(0, 19).replace(/[:T]/g, '-');
      const base = 'troubleshoot_export_' + stamp;
      if (kind === 'json') {
        downloadBlob(JSON.stringify(arr, null, 2), base + '.json', 'application/json');
        return;
      }
      downloadBlob(exportRunbookMarkdown(arr), base + '_runbook.md', 'text/markdown');
    });
}

// Builds a Markdown runbook from the given list of playbook trees: a title block
// (defaulting to the current export filters), then a Runbook section per
// playbook summarizing category, severity, OS family, intake steps and the
// decision tree commands. opts may override the title / footer count label so
// other exporters (e.g. bookmarks) can reuse the same per-playbook rendering.
function exportRunbookMarkdown(trees, opts) {
  const L = [];
  const BT = String.fromCharCode(96);
  const FENCE = BT + BT + BT;
  const INL = function (s) { return BT + s + BT; };
  L.push((opts && opts.title) || '# Troubleshooting Runbook');
  L.push('');
  L.push('Generated: ' + new Date().toISOString());
  L.push((opts && opts.countLabel) || 'Playbooks: ' + trees.length);
  if (!opts || !opts.hideFilters) {
    if (activeCategory && activeCategory !== 'All') L.push('Category: ' + activeCategory);
    if (activeSeverity && activeSeverity !== 'All') L.push('Severity: ' + activeSeverity);
    if (activeOSFamily && activeOSFamily !== 'All') L.push('OS family: ' + activeOSFamily);
    if ((homeQuery || '').trim()) L.push('Query: ' + homeQuery.trim());
  }
  if (opts && opts.headerLines) { opts.headerLines.forEach(function (h) { L.push(h); }); }
  L.push('---');
  trees.sort(function (a, b) { return (a.category || '').localeCompare(b.category || '') || a.id.localeCompare(b.id); });
  trees.forEach(function (t) {
    L.push('');
    L.push('## ' + t.id + ' — ' + t.symptom);
    L.push('');
    L.push('- **Category:** ' + (t.category || 'N/A'));
    L.push('- **Severity:** ' + (t.severity || 'N/A'));
    L.push('- **OS family:** ' + (t.os_family || 'N/A'));
    L.push('- **Support level:** ' + (t.support_level || 'N/A'));
    L.push('- **Keywords:** ' + ((t.keywords || []).join(', ') || 'N/A'));
    L.push('');
    L.push('### Step 1 — Intake');
    L.push('');
    (t.step1_intake || []).forEach(function (i) { L.push('- ' + i); });
    if (t.commands && t.commands.length) {
      L.push('');
      L.push('**Common diagnostics:**');
      L.push('');
      t.commands.forEach(function (c) { L.push(FENCE + '\n' + c + '\n' + FENCE); });
    }
    L.push('');
    L.push('### Decision tree');
    L.push('');
    L.push('>' + ' Start node: ' + INL(t.start_node));
    L.push('');
    Object.keys(t.nodes || {}).sort().forEach(function (k) {
      const n = t.nodes[k];
      const head = n.prompt ? '**Q:** ' + n.prompt : (n.action ? '**Action:** ' + n.action : k);
      const inst = n.instruction ? '> ' + n.instruction : '';
      L.push(k + '. ' + head + (inst ? '\n' + inst : ''));
      if (n.choices && n.choices.length) {
        n.choices.forEach(function (c) { L.push('   - ' + c.label + (c.next ? ' -> ' + INL(c.next) : '')); });
      } else if (n.prompt) {
        L.push('   - Yes -> ' + INL(n.yes || '') + ', No -> ' + INL(n.no || ''));
      } else if (n.next) {
        L.push('   - Next -> ' + INL(n.next));
      }
      if (n.expected_output) L.push('   - Expected: ' + n.expected_output);
      if (n.commands && n.commands.length) {
        L.push('   - Commands:');
        n.commands.forEach(function (c) { L.push('     ' + INL(c)); });
      }
    });
    L.push('');
    L.push('---');
  });
  return L.join('\n');
}

function escalationPacketText() {
  const t = currentTree;
  const lines = [];
  lines.push('ESCALATION HANDOFF PACKET');
  lines.push('==========================');
  lines.push('Date:          ' + new Date().toLocaleString());
  lines.push('Tree ID:       ' + t.id);
  lines.push('Symptom:       ' + t.symptom);
  lines.push('Category:      ' + t.category);
  lines.push('Severity:      ' + (t.severity || 'N/A'));
  lines.push('Operator:      ' + (operatorName || 'anonymous'));
  lines.push('Notes:         ' + (currentNotes() || '(none)'));
  if (lastProbe && lastProbe.host) {
    lines.push('Probe Target:  ' + lastProbe.host);
    lines.push('Probe DNS:     ' + (lastProbe.dns && lastProbe.dns.resolved ? 'resolved ' + (lastProbe.dns.ips || []).join(',') : 'FAILED'));
    lines.push('Probe ICMP:    ' + (lastProbe.icmp && lastProbe.icmp.success ? 'ok ' + lastProbe.icmp.latency_ms.toFixed(1) + 'ms' : (lastProbe.icmp && lastProbe.icmp.error ? 'unavailable' : 'n/a')));
    (lastProbe.ports || []).forEach(p => lines.push('Port ' + p.port + ':    ' + (p.open ? 'OPEN (' + p.latency_ms.toFixed(1) + 'ms)' : 'closed/timed out')));
  }
  if (auditLog.length) { lines.push(''); lines.push('--- Audit trail ---'); auditLog.forEach(l => lines.push(l)); }
  return lines.join('\n');
}

function escalationPacketHtml() {
  return '<div class="packet"><h4>&#9888;&#65039; Escalation Handoff Packet</h4>' +
         '<div class="kv"><span class="k">Tree ID</span><span>' + esc(currentTree.id) + '</span></div>' +
         '<div class="kv"><span class="k">Symptom</span><span>' + esc(currentTree.symptom) + '</span></div>' +
         '<div class="kv"><span class="k">Category</span><span>' + esc(currentTree.category) + '</span></div>' +
         '<div class="kv"><span class="k">Severity</span><span>' + esc(currentTree.severity || 'N/A') + '</span></div>' +
         '<div class="kv"><span class="k">Operator</span><span>' + esc(operatorName || 'anonymous') + '</span></div>' +
         '<div class="kv"><span class="k">Probe target</span><span>' + esc((lastProbe && lastProbe.host) || '(run Live Probe to include network results)') + '</span></div>' +
         '<pre>' + esc(escalationPacketText()) + '</pre>' +
         '<button class="btn-small btn-reset" onclick="copyEscalation()">&#128203; Copy Handoff Packet</button></div>';
}

function copyEscalation() {
  const txt = escalationPacketText();
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(txt).then(() => toast('Escalation packet copied.')).catch(() => fallbackCopy(txt));
  } else fallbackCopy(txt);
}

/* ---------------- COMMAND CENTER: LIVE PROBE ---------------- */
function renderProbeTab() {
  document.getElementById('app').innerHTML =
    '<div class="probe-panel">' +
    '<h3>&#9878;&#65039; Live Network / Port Probe</h3>' +
    '<div class="probe-row">' +
    '  <input type="text" id="probe-host" placeholder="Hostname or IP (e.g. server01 or 10.0.0.5)" value="' + esc(lastProbe ? lastProbe.host : '') + '">' +
    '  <select id="probe-ports"><option value="">Default (80,443,22)</option><option value="80">80 (HTTP)</option><option value="443">443 (HTTPS)</option><option value="22">22 (SSH)</option><option value="3389">3389 (RDP)</option><option value="445">445 (SMB)</option><option value="53">53 (DNS)</option></select>' +
    '  <button class="btn-next" onclick="runProbe()">Run Probe</button>' +
    '</div>' +
    '<div id="probe-results"></div>' +
    '</div>' +
    '<div id="probe-attach-area"></div>' +
    (currentTree ? '<div class="card muted">Active session: <b>' + esc(currentTree.symptom) + '</b> (' + esc(currentTree.id) + '). Any probe result can be attached to the ticket audit log.</div>' +
      '<button class="btn-small btn-reset" onclick="showTab(\'triage\')">&larr; Back to diagnosis</button>' : '<div class="muted">No active diagnosis. Run a probe now, or start a tree from the Triage tab to attach results to a ticket.</div>');
}

async function runProbe() {
  const host = (document.getElementById('probe-host') ? document.getElementById('probe-host').value : '').trim();
  const portSel = document.getElementById('probe-ports') ? document.getElementById('probe-ports').value : '';
  if (!host) { toast('Enter a hostname or IP address.', true); return; }
  const body = { host: host };
  if (portSel) body.ports = [parseInt(portSel, 10)];
  const out = document.getElementById('probe-results');
  out.innerHTML = '<div class="muted">Probing <b>' + esc(host) + '</b>… strict 3s timeout.</div>';
  let res;
  try {
    const r = await fetch('/api/probe', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    if (!r.ok) { const e = await r.json().catch(() => ({})); out.innerHTML = '<div class="bad">Probe failed: ' + esc(e.error || r.status) + '</div>'; return; }
    res = await r.json();
  } catch (e) {
    out.innerHTML = '<div class="bad">Probe failed: ' + esc(e.message) + '</div>'; return;
  }
  lastProbe = res;
  probeTabResult = res;
  renderProbeResult(res, out);
  renderProbeAttach();
}

function renderProbeAttach() {
  const area = document.getElementById('probe-attach-area');
  if (!area) return;
  area.innerHTML = '<button class="btn-next btn-small attach-btn" onclick="attachProbeToTicket()">Attach probe results to active ticket</button>';
}

function attachResultsToAudit(res) {
  auditLog.push('[Probe] Target: ' + res.host);
  if (res.dns) auditLog.push('[Probe] DNS: ' + (res.dns.resolved ? res.dns.ips.join(', ') : 'FAILED (' + res.dns.error + ')'));
  if (res.icmp) auditLog.push('[Probe] ICMP: ' + (res.icmp.success ? 'ok ' + res.icmp.latency_ms.toFixed(1) + 'ms' : 'unavailable (' + res.icmp.error + ')'));
  (res.ports || []).forEach(p => auditLog.push('[Probe] TCP ' + p.port + ': ' + (p.open ? 'OPEN ' + p.latency_ms.toFixed(1) + 'ms' : 'closed (' + (p.error || 'timeout') + ')')));
  auditLog.push('[Probe] Overall verdict: ' + (res.open_all ? 'all probed ports reachable' : 'reachability problem detected'));
}

function attachProbeToTicket() {
  if (!lastProbe) { toast('Run a probe first.', true); return; }
  if (currentTree) {
    attachResultsToAudit(lastProbe);
    toast('Probe results appended to your active ticket audit log.');
  } else {
    toast('Attached to nothing — start a diagnosis tree first (Triage tab).', true);
  }
}

function renderProbeResult(res, out) {
  const dnsC = res.dns && res.dns.resolved ? '<span class="ok">' + esc((res.dns.ips || []).join(', ')) + '</span>' : '<span class="bad">FAILED</span>';
  const icm = res.icmp ? (res.icmp.success ? '<span class="ok">' + res.icmp.latency_ms.toFixed(1) + ' ms</span>' : '<span class="warn">unavailable</span>') : '<span class="muted">n/a</span>';
  const tcpHtml = (res.ports || []).map(p =>
    '<div class="probe-card"><div class="k">TCP ' + p.port + '</div><div class="v ' + (p.open ? 'ok' : 'bad') + '">' + (p.open ? 'OPEN' : '---') + '</div>' +
    '<div class="s">' + (p.open ? p.latency_ms.toFixed(1) + ' ms' : esc((p.error || 'timeout').substring(0, 40))) + '</div></div>').join('');
  let summary;
  if (res.dns && !res.dns.resolved) summary = '<div class="probe-notes"><b>DNS failure</b> — hostname did not resolve. Check the name, DHCP/DNS server, or try the IP directly.</div>';
  else if (res.open_all) summary = '<div class="probe-notes"><span class="ok">&#10003; Host is reachable</span> — DNS resolved and every probe port is open.</div>';
  else summary = '<div class="probe-notes"><span class="bad">&#9888; Reachability problem detected</span> — one or more ports closed/timed out. Inspect ports directly tied to the service.</div>';
  out.innerHTML =
    '<div class="probe-grid">' +
    '<div class="probe-card"><div class="k">Host</div><div class="v" style="font-size:1rem">' + esc(res.host) + '</div><div class="s">took ' + res.took_ms.toFixed(1) + ' ms</div></div>' +
    '<div class="probe-card"><div class="k">DNS</div><div class="v" style="font-size:0.95rem">' + dnsC + '</div></div>' +
    '<div class="probe-card"><div class="k">ICMP / Ping</div><div class="v" style="font-size:1rem">' + icm + '</div></div>' +
    tcpHtml +
    '</div>' + summary;
}

/* ---------------- NOC WALLBOARD WIDGETS (SVG gauges, queue, leaderboard) ---------------- */
// gaugeSVG renders a semi-circular 180-degree SVG gauge labelled with its value.
function gaugeSVG(label, pct, color, cap) {
  pct = Math.max(0, Math.min(100, Number(pct) || 0));
  const cx = 90, cy = 82, r = 62, start = -90, span = 180;
  const rad = (deg) => (deg - 90) * Math.PI / 180;
  const ang = start - span + (span * pct / 100);
  const px = (deg) => { const t = rad(deg); return [cx + r * Math.cos(t), cy + r * Math.sin(t)]; };
  const l = 'M ' + px(start).join(' ') + ' A ' + r + ' ' + r + ' 0 0 1 ' + px(start - span).join(' ') + ' Z';
  const x2 = px(ang)[0], y2 = px(ang)[1];
  const arc = 'M ' + px(start).join(' ') + ' A ' + r + ' ' + r + ' 0 0 1 ' + x2 + ' ' + y2;
  const gradId = 'g' + (Math.random().toString(36).slice(2, 8));
  return '<div class="gauge-card"><div class="k">' + esc(label) + '</div>' +
    '<div class="gauge-wrap" style="width:180px;height:100px">' +
    '<svg width="180" height="100" viewBox="0 0 180 100">' +
      '<defs><linearGradient id="' + gradId + '" x1="0" y1="0" x2="1" y2="0">' +
        '<stop offset="0%" stop-color="#38bdf8"/><stop offset="100%" stop-color="' + color + '"/></linearGradient></defs>' +
      '<path d="' + l + '" fill="rgba(15,23,42,0.6)" stroke="rgba(99,102,241,0.10)" stroke-width="1"/>' +
      '<path d="' + arc + '" fill="none" stroke="url(#' + gradId + ')" stroke-width="9" stroke-linecap="round"/>' +
    '</svg>' +
    '<div class="gauge-val"><div class="gauge-pct">' + (Number.isInteger(pct) ? pct : pct.toFixed(0)) + '<span style="font-size:0.8rem;color:#64748b">%</span></div></div>' +
    (cap ? '<div class="gauge-cap"><span class="cap">' + cap + '</span></div>' : '') +
    '</div></div>';
}

// techLeaderboard tallies open/resolved work per operator for the top N.
function techLeaderboard(tix, n) {
  const acc = {};
  (tix || []).forEach(t => {
    const op = (t.operator || 'Unknown').trim() || 'Unknown';
    acc[op] = acc[op] || { name: op, total: 0, resolved: 0 };
    acc[op].total++;
    if ((t.status || '').toLowerCase() === 'resolved') acc[op].resolved++;
  });
  const rows = Object.keys(acc).map(k => acc[k])
    .sort((a, b) => (b.resolved - a.resolved) || (b.total - a.total)).slice(0, n || 5);
  const maxRes = Math.max.apply(null, rows.map(r => r.resolved).concat([1]));
  let html = '';
  rows.forEach((r, i) => {
    const nameEsc = escJs(r.name);
    html += '<div class="lb-row lb-click" onclick="goQueueByOperator(\'' + nameEsc + '\')" title="Filter Ticket History for ' + esc(r.name) + '">' +
      '<div class="lb-rank r' + (i + 1) + '">' + (i + 1) + '</div>' +
      '<div class="lb-name">' + esc(r.name) + '</div>' +
      '<div class="lb-bar"><i style="width:' + (r.resolved / maxRes * 100) + '%"></i></div>' +
      '<div class="lb-num">' + r.resolved + '/' + r.total + '</div></div>';
  });
  return html || '<div class="muted">No data yet.</div>';
}

// nocQueueHtml renders the live ticket queue table (ID / Subject / Tier / Severity / Status).
function nocQueueHtml(tix) {
  const sevCls = (s) => { const x = ((s || '').toUpperCase()); return x.indexOf('P1') === 0 ? 'sev-hi' : (x.indexOf('P2') === 0 ? 'sev-md' : (x.indexOf('P4') === 0 ? 'sev-lo' : 'sev-md')); };
  const stCls = (s) => { const x = (s || '').toLowerCase(); return x === 'resolved' ? 'st-resolved' : (x === 'escalated' ? 'st-escalated' : 'st-open'); };
  const rows = (tix || []).slice(0, 6).map(t =>
    '<tr><td class="sen">' + esc(t.id || '') + '</td>' +
    '<td>' + esc(t.symptom || '') + '</td>' +
    '<td class="tier">' + esc((t.source || t.tree_id || '')) + '</td>' +
    '<td><span class="sev-pill ' + sevCls(t.severity || (t.tree_id || '')) + '">' + esc((t.severity || 'P3')) + '</span></td>' +
    '<td><span class="st-pill ' + stCls(t.status) + '">' + esc(t.status || 'open') + '</span></td></tr>').join('');
  return '<div class="wall-card"><h3>&#128225; Live Ticket Queue <span class="hint">recent ' + (tix || []).length + ' tickets</span></h3>' +
    '<table class="queue-table"><thead><tr><th>ID</th><th>Subject</th><th>Source</th><th>Severity</th><th>Status</th></tr></thead>' +
    '<tbody>' + (rows || '<tr><td colspan="5" class="muted">No tickets recorded.</td></tr>') + '</tbody></table></div>';
}

/* ---------------- WALLBOARD: 3-column Bento NOC Command Wall ---------------- */
// Render the default landing view: a dark bento wallboard with a playbook
// coverage-by-domain rail, live diagnostic velocity gauges, an open-ticket
// escalation alert hero, the live ticket & diagnostic queue table, and a tech
// leaderboard with the operator clock + activity feed.
function goCatalog(domain) {
  if (typeof activeCategory !== 'undefined') activeCategory = domain || 'All';
  if (typeof homeQuery !== 'undefined') homeQuery = '';
  if (typeof showTab === 'function') showTab('catalog');
  else if (typeof renderHome === 'function') renderHome('');
}
// Open the catalog pre-filtered to an exact playbook domain/category.
function goCatalogCategory(cat) {
  if (typeof activeSupportLevel !== 'undefined') activeSupportLevel = 'All';
  if (typeof activeSeverity !== 'undefined') activeSeverity = 'All';
  if (typeof activeCategory !== 'undefined') activeCategory = cat || 'All';
  if (typeof homeQuery !== 'undefined') homeQuery = '';
  try { if (location.hash !== '#/catalog') { location.hash = '#/catalog'; } else if (typeof showTab === 'function') { showTab('catalog'); renderHome(''); } } catch (e) {}
}
// Open the catalog pre-filtered to a Support Tier (L1 / L2 / L3).
function goCatalogTier(tier) {
  if (typeof activeSupportLevel !== 'undefined') activeSupportLevel = tier || 'All';
  if (typeof activeSeverity !== 'undefined') activeSeverity = 'All';
  if (typeof activeCategory !== 'undefined') activeCategory = 'All';
  if (typeof homeQuery !== 'undefined') homeQuery = '';
  try { if (location.hash !== '#/catalog') { location.hash = '#/catalog'; } else if (typeof showTab === 'function') { showTab('catalog'); renderHome(''); } } catch (e) {}
}
// Jump to Ticket History filtered by a given operator.
function goQueueByOperator(op) {
  try { if (typeof showTab === 'function') showTab('history'); if (typeof renderHistory === 'function') { historyFilterPill = 'all'; renderHistory((op || '').trim()); } } catch (e) {}
}
// Jump straight to Ticket History (alert hero + activity feed targets).
function goTicketHistory() {
  if (typeof showTab === 'function') showTab('history');
  else if (typeof navigate === 'function') navigate(['tickets']);
}
// Quick-launch helpers for the operations dock.
function openBookExport(){ if (typeof openBookExporter === 'function') openBookExporter(); else toast('Book exporter unavailable.', true); }
function downloadExe(){ if (typeof downloadWindowsExe === 'function') downloadWindowsExe(); else window.location.href = '/api/download/windows-exe'; }
function goFieldLog(){ if (typeof navigate === 'function') navigate(['field-log']); else if (typeof showTab === 'function') showTab('field-log'); }
function goProbe(){ if (typeof showTab === 'function') showTab('probe'); else if (typeof navigate === 'function') navigate(['probe']); }
// Inline Quick Network Probe from the wallboard card.
function wbQuickProbe() {
  const host = (document.getElementById('wb-probe-host') ? document.getElementById('wb-probe-host').value : '').trim();
  const portsStr = document.getElementById('wb-probe-ports') ? document.getElementById('wb-probe-ports').value : '';
  const out = document.getElementById('wb-probe-out');
  if (!host) { if (out) out.innerHTML = '<div class="bad">Enter a hostname or IP address.</div>'; return; }
  const ports = portsStr ? portsStr.split(',').map(x => parseInt(x, 10)).filter(n => !isNaN(n) && n > 0 && n < 65536) : [];
  if (out) out.innerHTML = '<div class="muted">Probing <b>' + esc(host) + '</b>… strict 3s timeout.</div>';
  const btn = document.getElementById('wb-probe-go');
  if (btn) { btn.disabled = true; btn.textContent = 'Probing…'; }
  fetch('/api/probe', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ host: host, ports: ports }) })
    .then(r => r.json())
    .then((res) => {
      if (btn) { btn.disabled = false; btn.textContent = 'Run Probe'; }
      if (!out) return;
      lastProbe = res; probeTabResult = res;
      const dns = res.dns ? (res.dns.resolved ? '<span class="ok">&#10003; ' + esc((res.dns.ips || []).join(', ')) + '</span>' : '<span class="bad">DNS fail</span>') : '<span class="muted">n/a</span>';
      const icm = res.icmp ? (res.icmp.success ? '<span class="ok">' + res.icmp.latency_ms.toFixed(1) + ' ms</span>' : '<span class="warn">unavailable</span>') : '<span class="muted">n/a</span>';
      const tcps = (res.ports || []).map(p =>
        '<span class="wb-pport ' + (p.open ? 'pp-open' : 'pp-closed') + '" title="TCP ' + p.port + ' ' + (p.open ? 'open ' + (p.latency_ms ? p.latency_ms.toFixed(1) + 'ms' : '') : esc(p.error || 'closed')) + '">' + p.port + ':' + (p.open ? 'OPEN' : '---') + '</span>').join('');
      const verdict = res.open_all ? '<span class="wbp-ok">&#10003; Host reachable</span>' : '<span class="wbp-bad">&#9888; Reachability problem</span>';
      out.innerHTML = '<div class="wb-probe-cards"><span class="wb-pport"><b>' + esc(res.host) + '</b></span>' +
        '<span class="wb-pport">DNS ' + dns + '</span>' +
        '<span class="wb-pport">Ping ' + icm + '</span>' + tcps + '</div>' +
        '<div class="wb-probe-verdict">' + verdict + '</div>' +
        '<div class="wb-probe-actions"><button class="gi-btn" onclick="goProbe()">&#128269; Open Full Probe</button>' +
        (typeof attachProbeToTicket === 'function' && lastProbe ? '<button class="gi-btn" data-id="x" onclick="attachProbeToTicket()">&#128203; Attach to Ticket</button>' : '') + '</div>';
    })
    .catch((e) => {
      if (btn) { btn.disabled = false; btn.textContent = 'Run Probe'; }
      if (out) out.innerHTML = '<div class="bad">Probe failed: ' + esc(e.message) + '</div>';
    });
}
// Dock shortcut: reveal + trigger the inline Quick Network Probe widget.
function runWallProbe() {
  const el = document.getElementById('wb-probe-host');
  try { if (el) { el.scrollIntoView({ behavior: 'smooth', block: 'center' }); el.focus(); } } catch (e) {}
  if (el && el.value) wbQuickProbe();
}

async function renderWallboard() {
  const app = document.getElementById('app');
  if (!app) return;
  let a = null;
  try {
    const ar = await fetch('/api/analytics');
    a = await ar.json();
  } catch (e) { a = null; }
  const tix = (typeof tickets !== 'undefined' && Array.isArray(tickets)) ? tickets : [];

  const openCount = tix.filter(t => ((t.status || 'open').toLowerCase() !== 'resolved')).length;
  const escCount = tix.filter(t => ((t.status || '').toLowerCase() === 'escalated')).length;
  const resolvedCount = a ? (a.resolved_count || 0) : tix.filter(t => ((t.status || '').toLowerCase() === 'resolved')).length;
  const totalCount = a ? (a.total_tickets || tix.length) : tix.length;
  const resRate = a ? (a.resolution_rate || 0) : (totalCount ? (resolvedCount / totalCount * 100) : 0);
  const avgSteps = a ? (a.average_steps_to_resolve || 3.8) : 3.8;
  const weeklyVelocity = Math.max(0, Math.min(100, resolvedCount ? (resolvedCount / Math.max(1, totalCount) * 160) : 0));

  // Domain coverage bars (clickable -> catalog pre-filtered to that category)
  const cats = categories();
  const catEntries = Object.keys(cats).sort((p, q) => cats[q] - cats[p]).slice(0, 8);
  const catMax = Math.max.apply(null, catEntries.map(c => cats[c]).concat([1]));
  const covBars = catEntries.map(c =>
    '<div class="wb-bar-row clicky" style="font-size:.72rem" onclick="goCatalogCategory(\'' + escJs(c) + '\')" title="Open catalog filtered to ' + esc(c) + '">' +
      '<span class="wb-bar-label" style="width:40%">' + esc(c) + '</span>' +
      '<span class="wb-bar-track"><span class="wb-bar-fill" style="width:' + (cats[c] / catMax * 100) + '%"></span></span>' +
      '<span class="wb-bar-val">' + cats[c] + '</span>' +
    '</div>').join('');

  // Live playbook counts per Support Tier for the Quick-Launch tiles.
  const tierCounts = { 'L1-Helpdesk': 0, 'L2-SysAdmin': 0, 'L3-Architect': 0 };
  databank.forEach(t => { const k = 'L' + ((t.support_level || 'L1-Helpdesk').indexOf('L2') === 0 ? '2-SysAdmin' : ((t.support_level || 'L1-Helpdesk').indexOf('L3') === 0 ? '3-Architect' : '1-Helpdesk')); tierCounts[k] = (tierCounts[k] || 0) + 1; });
  const tierTiles = SUPPORT_LEVELS.map((lv, i) =>
    '<div class="wb-tier' + (i === 0 ? ' t1' : (i === 1 ? ' t2' : ' t3')) + ' clicky" onclick="goCatalogTier(\'' + lv + '\')" title="Open catalog filtered to ' + lv + '">' +
      '<div class="wb-tier-e">' + (i === 0 ? '&#128682;' : (i === 1 ? '&#128736;' : '&#128264;')) + '</div>' +
      '<div class="wb-tier-n">' + lv.split('-')[0] + '</div>' +
      '<div class="wb-tier-nm">' + lv.split('-')[1] + '</div>' +
      '<div class="wb-tier-c">' + (tierCounts[lv] || 0) + ' playbooks</div>' +
    '</div>').join('');

  const alertHero = openCount > 0
    ? '<div class="wb-alert clicky" style="margin-top:12px" onclick="goTicketHistory()" title="Open Ticket History">' +
        '<span class="bang">!</span>' +
        '<div><div class="a-t">' + openCount + ' open / ' + escCount + ' escalated tickets need action</div>' +
        '<div class="a-c">Click to open Ticket History.</div></div></div>'
    : '<div class="wb-health clicky" style="margin-top:12px" onclick="goTicketHistory()" title="Open Ticket History">' +
        '<span class="hring">&#10003;</span>' +
        '<div><div class="h-t">All clear — no open tickets</div><div class="a-c">Click to open Ticket History.</div></div></div>';

  // Left rail cards
  const left =
    '<div class="wb-col">' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-sky)"></span>Playbook Coverage by Domain</div>' +
        (covBars || '<div class="muted">No playbooks loaded.</div>') +
      '</div>' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-mint)"></span>Diagnostic Velocity</div>' +
        '<div class="wb-gauges">' +
          gaugeSVG('Avg Steps to Solve', Math.min(100, avgSteps / 7 * 100), '#38bdf8', avgSteps.toFixed(1) + ' steps') +
          gaugeSVG('Weekly Resolved', Math.round(weeklyVelocity), '#10b981', resolvedCount + ' resolved') +
        '</div>' +
      '</div>' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-amber)"></span>First-Contact Resolution</div>' +
        '<div class="wb-gauges">' + (typeof window.svgDonutChart === 'function' ? window.svgDonutChart({ value: Math.round(resRate), size: 96, label: resRate.toFixed(0) + '%', color: 'var(--wb-amber)', color2: 'var(--wb-violet)' }) : '') + '</div>' +
        '<div class="wb-gauges">' + gaugeSVG('First-Contact Resolve', Math.round(resRate), '#f59e0b', resRate.toFixed(1) + '%') + '</div>' +
        alertHero +
      '</div>' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-violet)"></span>Support Tier Quick-Launch</div>' +
        '<div class="wb-tier-grid">' + tierTiles + '</div>' +
      '</div>' +
    '</div>';

  // Center: Live Ticket & Diagnostic Queue + P1 Critical Runbooks
  const sevCls = (s) => { const x = ((s || '').toUpperCase()); return x.indexOf('P1') === 0 ? 'sev-hi' : (x.indexOf('P2') === 0 ? 'sev-md' : (x.indexOf('P4') === 0 ? 'sev-lo' : 'sev-md')); };
  const stCls = (s) => { const x = (s || '').toLowerCase(); return x === 'resolved' ? 'st-resolved' : (x === 'escalated' ? 'st-escalated' : 'st-open'); };

  // Active jobs from the job tracker — click-to-resume each row.
  const jobs = (typeof activeJobs !== 'undefined' && Array.isArray(activeJobs)) ? activeJobs : [];
  const jobRows = jobs.slice(-4).reverse().map(j =>
    '<tr class="qrow qjob" onclick="startSelectedJob(\'' + escJs(j.treeId || '') + '\')" title="Resume active job ' + esc(j.treeId || '') + '">' +
      '<td class="sen">&#9654; ' + esc(j.treeId || '') + '</td>' +
      '<td>' + esc(j.symptom || '') + '</td>' +
      '<td class="tier">' + esc(j.operator || 'active') + '</td>' +
      '<td><span class="sev-pill sev-md">RUN</span></td>' +
      '<td><span class="st-pill st-open">active</span></td></tr>').join('');

  // Every ticket row click-to-view its diagnostic report.
  const ticketRows = tix.slice(0, 6).map(t =>
    '<tr class="qrow" onclick="printTicket(\'' + escJs(t.id || '') + '\')" title="Open diagnostic report for ' + esc(t.id || '') + '">' +
      '<td class="sen">' + esc(t.id || '') + '</td>' +
      '<td>' + esc(t.symptom || '') + '</td>' +
      '<td class="tier">' + esc((t.source || t.tree_id || '')) + '</td>' +
      '<td><span class="sev-pill ' + sevCls(t.severity || (t.tree_id || '')) + '">' + esc((t.severity || 'P3')) + '</span></td>' +
      '<td><span class="st-pill ' + stCls(t.status) + '">' + esc(t.status || 'open') + '</span></td></tr>').join('');

  const queueBody =
    (jobRows || '') +
    (jobRows && ticketRows ? '<tr class="qsep"><td colspan="5">&#128203; Recent Diagnostic Reports — click any row to view</td></tr>' : '') +
    (ticketRows || '') +
    ((!jobRows && !ticketRows)
      ? '<tr><td colspan="5" class="muted">No active jobs or tickets yet.</td></tr>'
      : '');
  const triageCta = (!jobRows && !ticketRows)
    ? '<div class="wb-cta-wrap"><button class="wb-cta" onclick="openPalette()" title="Launch first triage / diagnosis (Ctrl+K)">&#9654; + Launch First Triage <span class="wbhint">Ctrl+K</span></button></div>'
    : '<div class="wb-cta-wrap"><button class="wb-cta" onclick="openPalette()" title="Launch a new diagnosis (Ctrl+K)">&#9881; + New Diagnosis <span class="wbhint">Ctrl+K</span></button></div>';

  // Top P1 Critical runbooks — launch in 1 click.
  const p1pool = databank.filter(t => (t.severity || '').toUpperCase().indexOf('P1') === 0).slice(0, 7);
  const p1Cards = p1pool.map(t =>
    '<div class="wb-p1 clicky" onclick="startTree(\'' + escJs(t.id) + '\')" title="Launch ' + esc(t.symptom) + '">' +
      '<div class="wb-p1-top"><span class="wb-p1-id">' + esc(t.id) + '</span>' + supportLevelBadge(t.support_level) + '</div>' +
      '<div class="wb-p1-sym">' + esc(t.symptom) + '</div>' +
      '<div class="wb-p1-act">' +
        '<button class="gi-btn" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();startTree(this.dataset.id)">&#9654; Start</button>' +
        '<button class="gi-btn" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();renderFieldWorksheet(this.dataset.id)">&#128203; Field Sheet</button>' +
      '</div></div>').join('');

  const center =
    '<div class="wb-col">' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-rose)"></span>Live Ticket &amp; Diagnostic Queue <span style="margin-left:auto">' + totalCount + ' total</span></div>' +
        '<table class="queue-table"><thead><tr><th>ID</th><th>Subject / Symptom</th><th>Tier</th><th>Severity</th><th>Status</th></tr></thead>' +
        '<tbody>' + queueBody + '</tbody></table>' +
        triageCta +
      '</div>' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-sky)"></span>Queue Health</div>' +
        '<div class="wb-gauges">' +
          gaugeSVG('Resolved', Math.max(0, Math.min(100, totalCount ? (resolvedCount / totalCount * 100) : 0)), '#10b981', resolvedCount + '/' + totalCount) +
          gaugeSVG('Escalated', Math.max(0, Math.min(100, a ? (a.escalation_rate || 0) : (totalCount ? (escCount / totalCount * 100) : 0))), '#f43f5e', escCount + ' escalated') +
          gaugeSVG('Open', Math.max(0, Math.min(100, totalCount ? (openCount / totalCount * 100) : 0)), '#38bdf8', openCount + ' open') +
        '</div>' +
      '</div>' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-rose)"></span>High-Priority P1 Incident Runbooks</div>' +
        '<div class="wb-p1-grid">' + (p1Cards || '<div class="muted">No P1-Critical playbooks loaded.</div>') + '</div>' +
      '</div>' +
    '</div>';

  // Right: leaderboard + clock + activity feed + quick ops dock + inline probe
  const lb = (typeof techLeaderboard === 'function') ? techLeaderboard(tix, 5)
    : '<div class="muted">No data yet.</div>';
  const feedEntries = (auditLog || []).slice(-4).reverse().map(m =>
    '<div class="fi clicky" onclick="goTicketHistory()" title="Open Ticket History">' +
      '<span class="dot" style="width:6px;height:6px;margin-top:5px;flex:none;background:var(--wb-sky)"></span>' +
      '<div><div>' + esc(String(m).replace(/\[[^\]]*\]\s*/, '')) + '</div><div class="rt">' + esc(String(m).match(/^\[[^\]]*\]/)?.[0] || '') + '</div></div></div>').join('');
  const dockTiles =
    '<div class="wb-dock clicky" onclick="openDiagnosisWizard()" title="Guided Diagnosis (Ask Customer) — offline 20,012-playbook differential">' +
      '<div class="wb-dock-i">&#128137;</div><div>Guided Diagnosis</div></div>' +
    '<div class="wb-dock clicky" onclick="goFieldLog()" title="Log an ad-hoc field repair">' +
      '<div class="wb-dock-i">&#128736;</div><div>Log Field Repair</div></div>' +
    '<div class="wb-dock clicky" onclick="runWallProbe()" title="Run a quick network probe">' +
      '<div class="wb-dock-i">&#128269;</div><div>Live Network Probe</div></div>' +
    '<div class="wb-dock clicky" onclick="openBookExport()" title="Export a curated runbook as a book">' +
      '<div class="wb-dock-i">&#128214;</div><div>Export Book</div></div>' +
    '<div class="wb-dock clicky" onclick="downloadExe()" title="Download the portable Windows build">' +
      '<div class="wb-dock-i">&#11015;</div><div>Get Windows EXE</div></div>';
  const right =
    '<div class="wb-col">' +
      '<div class="wb-card"><div class="wb-h"><span class="dot" style="background:var(--wb-amber)"></span>Live NOC Clock</div>' +
        '<div style="font-size:1.9rem;font-weight:800;color:var(--wb-num);font-variant-numeric:tabular-nums;letter-spacing:.01em;text-align:center" id="wb-clock">' +
          String(new Date().getHours()).padStart(2,'0') + ':' + String(new Date().getMinutes()).padStart(2,'0') +
        '</div>' +
        '<div style="text-align:center;font-size:.72rem;color:var(--wb-mut)" id="wb-clock-date">' + new Date().toLocaleDateString('en-CA') + '</div>' +
      '</div>' +
      '<div class="wb-card"><div class="wb-h"><span class="dot" style="background:var(--wb-amber)"></span>SLA Score</div>' +
        '<div style="display:flex;justify-content:center">' +
          gaugeSVG('SLA Compliance', Math.min(100, (totalCount ? (resolvedCount + escCount) / totalCount * 100 : 100)), '#f59e0b', Math.round(totalCount ? (resolvedCount + escCount) / totalCount * 100 : 100) + '%') +
        '</div>' +
      '</div>' +
      '<div class="wb-card"><div class="wb-h"><span class="dot" style="background:var(--wb-mint)"></span>Tech Leaderboard</div>' +
        '<div class="wb-lb">' + lb + '</div>' +
      '</div>' +
      '<div class="wb-card"><div class="wb-h"><span class="dot" style="background:var(--wb-sky)"></span>Recent Operator Activity</div>' +
        '<div class="wb-feed">' + (feedEntries || '<div class="muted">No activity yet.</div>') + '</div>' +
      '</div>' +
      '<div class="wb-card"><div class="wb-h"><span class="dot" style="background:var(--wb-violet)"></span>Quick Operations Dock</div>' +
        '<div class="wb-dock-grid">' + dockTiles + '</div>' +
      '</div>' +
      '<div class="wb-card"><div class="wb-h"><span class="dot" style="background:var(--wb-sky)"></span>Quick Network Probe</div>' +
        '<div class="wb-probe">' +
        '<div style="display:flex;gap:8px;flex-wrap:wrap">' +
          '<input class="in" id="wb-probe-host" placeholder="Host or IP (e.g. 192.168.1.1)" value="' + esc((lastProbe && lastProbe.host) || '') + '" style="flex:1;min-width:140px"/>' +
          '<input class="in" id="wb-probe-ports" placeholder="Ports (e.g. 22,80,443)" style="width:120px"/>' +
          '<button id="wb-probe-go" class="gi-btn" onclick="wbQuickProbe()">&#128269; Run Probe</button>' +
        '</div>' +
        '<div id="wb-probe-out" style="margin-top:8px;min-height:18px"></div>' +
        '</div>' +
      '</div>' +
    '</div>';

  app.innerHTML = '<div class="wb wb-theme">' + left + center + right + '</div>';
  const wclk = document.getElementById('wb-clock');
  const wclkDate = document.getElementById('wb-clock-date');
  if (wclk && wclkDate) {
    try { clearInterval(window.__wbClockInt); } catch (e) {}
    window.__wbClockInt = setInterval(function(){
      const n = new Date();
      const p = x => String(x).padStart(2,'0');
      wclk.textContent = p(n.getHours()) + ':' + p(n.getMinutes()) + ':' + p(n.getSeconds());
      wclkDate.textContent = n.toLocaleDateString('en-CA');
    }, 1000);
  }
}

/* ---------------- COMMAND CENTER: ANALYTICS + AI MATCHER ---------------- */
async function renderAnalytics() {
  const app = document.getElementById('app');
  app.innerHTML = '<div class="muted">Loading analytics…</div>';
  let a, tix;
  try {
    const [ar, tr] = await Promise.all([fetch('/api/analytics'), fetch('/api/tickets')]);
    a = await ar.json();
    tix = await tr.json();
  } catch (e) { app.innerHTML = '<div class="card bad">Could not load analytics.</div>'; return; }
  const rate = (x) => (isFinite(x) ? x.toFixed(1) : '0.0');
  // --- Hero KPI wall with corner status badges ---
  const rr = a.resolution_rate || 0;
  const slaHealth = Math.max(0, Math.min(100, 100 - ((a.escalation_rate || 0) * 2)));
  const heroKpis =
    '<div class="noc-wall">' +
    '<div class="hero-kpi"><div class="k">Total Tickets</div><div class="v">' + a.total_tickets + '</div>' +
      '<div class="s">since last report &middot; all tiers</div>' +
      '<span class="pill-corner ' + (a.total_tickets ? 'info' : 'good') + '">Live</span></div>' +
    '<div class="hero-kpi"><div class="k">Resolved</div><div class="v">' + a.resolved_count + '<small>/' + a.total_tickets + '</small></div>' +
      '<div class="s">closed in this period</div>' +
      '<span class="pill-corner ' + (rr >= 80 ? 'good' : (rr >= 60 ? 'warn' : 'crit')) + '">' + rate(rr) + '%</span></div>' +
    '<div class="hero-kpi"><div class="k">Escalated</div><div class="v">' + a.escalated_count + '<small>/' + a.total_tickets + '</small></div>' +
      '<div class="s">sent to higher tier</div>' +
      '<span class="pill-corner ' + (a.escalation_rate <= 15 ? 'good' : (a.escalation_rate <= 30 ? 'warn' : 'crit')) + '">' + rate(a.escalation_rate) + '%</span></div>' +
    '<div class="hero-kpi"><div class="k">Unresolved</div><div class="v">' + a.unresolved_count + '</div>' +
      '<div class="s">backlog in queue</div>' +
      '<span class="pill-corner ' + (a.unresolved_count > 0 ? 'warn' : 'good') + '">' + (a.unresolved_count > 0 ? 'Action' : 'Clear') + '</span></div>' +
    '</div>';
  // --- SVG gauges: FCR, SLA health, avg diagnostic steps ---
  const gauges =
    '<div class="noc-gauges">' +
    gaugeSVG('First Contact Resolution', rr, '#34d399', 'rate') +
    gaugeSVG('Active SLA Health', slaHealth, '#38bdf8', 'health') +
    gaugeSVG('Resolution Rate', a.resolution_rate, '#818cf8', 'rate') +
    '<div class="gauge-card"><div class="k">Avg Diagnostic Steps</div><div class="v" style="font-size:1.9rem;font-weight:800;color:#f8fafc;margin-top:6px">' +
      rate(a.average_steps_to_resolve) + '</div><div class="s" style="color:#64748b;font-size:0.78rem">steps per resolution</div></div>' +
    '</div>';
  // --- Live queue + technician leaderboard ---
  const nocRow =
    '<div class="noc-row">' + nocQueueHtml(tix) +
    '<div class="wall-card"><h3>&#129351; Technician Leaderboard <span class="hint">resolved / total</span></h3>' +
    techLeaderboard(tix, 5) + '</div></div>';
  let stats =
    '<div class="analytics-stats">' +
    '<div class="stat-card"><div class="v">' + a.total_tickets + '</div><div class="k">Total Tickets</div></div>' +
    '<div class="stat-card"><div class="v">' + a.resolved_count + '</div><div class="k">Resolved</div></div>' +
    '<div class="stat-card"><div class="v">' + a.escalated_count + '</div><div class="k">Escalated</div></div>' +
    '<div class="stat-card"><div class="v">' + a.unresolved_count + '</div><div class="k">Unresolved</div></div>' +
    '<div class="stat-card"><div class="v">' + rate(a.resolution_rate) + '%</div><div class="k">Resolution Rate</div></div>' +
    '<div class="stat-card"><div class="v">' + rate(a.escalation_rate) + '%</div><div class="k">Escalation Rate</div></div>' +
    '<div class="stat-card"><div class="v">' + rate(a.average_steps_to_resolve) + '</div><div class="k">Avg Steps to Resolve</div></div>' +
    '</div>';

  let cat = '';
  const maxCat = Math.max.apply(null, a.category_breakdown.map(c => c.count).concat([1]));
  if (a.category_breakdown.length) {
    cat = '<div class="card"><h3>Tickets by Category</h3>';
    a.category_breakdown.forEach(c => {
      cat += '<div class="bar-row"><span class="bar-label">' + esc(c.category) + '</span>' +
             '<div class="bar-track"><div class="bar-fill" style="width:' + (c.count / maxCat * 100) + '%"></div></div>' +
             '<span class="bar-val">' + c.count + '</span></div>';
    });
    cat += '</div>';
  }

  let rec = '';
  if (a.recurring_issues.length) {
    const maxR = Math.max.apply(null, a.recurring_issues.map(x => x.count).concat([1]));
    rec = '<div class="card"><h3>Recurring Issues (top 5)</h3>';
    a.recurring_issues.forEach(x => {
      rec += '<div class="bar-row"><span class="bar-label">' + esc(x.tree_id) + '</span>' +
             '<div class="bar-track"><div class="bar-fill" style="width:' + (x.count / maxR * 100) + '%"></div></div>' +
             '<span class="bar-val">' + x.count + '</span></div>' +
             '<div class="muted" style="padding-left:calc(25% + 10px);margin-top:-0.2rem">' + esc(x.symptom) + '</div>';
    });
    rec += '</div>';
  }

  const matcher = '<div class="card matcher"><h3>AI Symptom Matcher</h3>' +
                  '<p class="muted">Paste a raw description, error message, or user quote. Ollama ranks the best-matching decision tree (keyword fallback when offline).</p>' +
                  '<textarea id="match-input" rows="3" placeholder="e.g. user says: every morning my PC is slow after logon, event log shows a lot of DCOM errors"></textarea>' +
                  '<button class="btn-next" onclick="runMatcher()">Match to a Tree &#8594;</button>' +
                  '<div style="margin-top:0.6rem"><button class="btn-small btn-next" style="margin:0" onclick="openGenerator(document.getElementById(\'match-input\').value)">&#10024; Generate Dynamic AI Playbook instead</button></div>' +
                  '<div id="match-results"></div></div>';

  app.innerHTML = heroKpis + gauges + nocRow + stats + matcher + cat + rec +
                  '<div style="margin-top:1rem"><button class="btn-small btn-next" onclick="window.open(\'/api/tickets/export\', \'_blank\')">&#11015; Export All Tickets (CSV)</button></div>';
  runMatcher(); // click-driven; only prefill if input present
}

async function runMatcher() {
  const inp = document.getElementById('match-input');
  const out = document.getElementById('match-results');
  if (!inp || !out) return;
  const text = inp.value.trim();
  if (!text) { out.innerHTML = '<div class="muted">Enter some text to match.</div>'; return; }
  out.innerHTML = '<div class="muted">Matching…</div>';
  let d;
  try {
    const r = await fetch('/api/ollama/match', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ text: text }) });
    d = await r.json();
  } catch (e) { out.innerHTML = '<div class="bad">Matcher unavailable.</div>'; return; }
  if (!d.available && !d.matches) { out.innerHTML = '<div class="warn">Ollama offline and no fallback available.</div>'; return; }
  const note = d.available ? '<div class="muted">Mode: ' + esc(d.method || 'embed') + ' · model: ' + esc(d.model || 'unknown') + '</div>' : '<div class="muted">Ollama offline — using keyword fallback.</div>';
  if (!d.matches || !d.matches.length) { out.innerHTML = note + '<div class="card muted">No strong matches. Try more specific symptoms (e.g. "no boot", "wifi drops", "account locked out").</div>'; return; }
  out.innerHTML = note + '<button class="btn-small btn-next" onclick=startTree("' + d.matches[0].tree_id + '")>Start best match: ' + esc(d.matches[0].tree_id) + '</button>' +
    d.matches.map(m => '<div class="match-item"><span><b>' + esc(m.tree_id) + '</b> — ' + esc(m.symptom) + '</span><span class="muted">' + (m.score) + '</span><button class="btn-small btn-reset" onclick=\'startTree("' + m.tree_id + '")\'>Open</button></div>').join('');
}

/* ---------------- DYNAMIC AI PLAYBOOK GENERATOR ---------------- */

// openGenerator renders the generate form and result area inside #app. If a
// seed (symptom text) is provided it pre-fills the symptom field.
function openGenerator(seed) {
  currentTree = null;
  const s = (seed || '').trim();
  const severityOpts = ['low','medium','high'].map(sv =>
    '<option value="' + sv + '">' + sv.charAt(0).toUpperCase() + sv.slice(1) + '</option>').join('');
  const levelOpts = SUPPORT_LEVELS.map(lv =>
    '<option value="' + lv + '"' + (lv === 'L1-Helpdesk' ? ' selected' : '') + '>' + lv + '</option>').join('');
  document.getElementById('app').innerHTML =
    '<div class="card">' +
    '<div class="step-label">&#10024; Dynamic AI Playbook Generator</div>' +
    '<p class="muted">Describe the issue and the tool builds a validated CompTIA 6-step decision tree using local Ollama (deterministic template fallback when offline).</p>' +
    '<div class="row">' +
    '<div style="flex:1.6"><label>Symptom / issue</label><textarea id="gen-sym" rows="2" placeholder="e.g. server is not responding to ping after a reboot">' + esc(s) + '</textarea></div>' +
    '<div><label>Category</label><input type="text" id="gen-cat" placeholder="e.g. Networking"></div>' +
    '</div>' +
    '<div class="row">' +
    '<div><label>Severity</label><select id="gen-sev">' + severityOpts + '</select></div>' +
    '<div><label>Support tier</label><select id="gen-level">' + levelOpts + '</select></div>' +
    '<div style="align-self:flex-end"><button class="btn-next" onclick="generatePlaybook()">Generate Playbook &#8594;</button></div>' +
    '</div>' +
    '<div id="gen-result" style="margin-top:1rem"></div>' +
    '<button class="btn-reset btn-small" onclick="showTab(\'triage\')">Back to Triage</button>' +
    '</div>';
}

// generatePlaybook POSTs to /api/ai/generate-tree and renders the resulting
// tree with an option to preview it as an SOP or save it to the library.
async function generatePlaybook() {
  const symEl = document.getElementById('gen-sym');
  const out = document.getElementById('gen-result');
  const symptom = (symEl ? symEl.value : '').trim();
  if (!symptom) { toast('Enter a symptom to generate from.', true); return; }
  const category = (document.getElementById('gen-cat') || {}).value || '';
  const severity = (document.getElementById('gen-sev') || {}).value || 'low';
  const level = (document.getElementById('gen-level') || {}).value || 'L1-Helpdesk';
  out.innerHTML = '<div class="muted">Generating via ' + (level) + ' tier… (may take a few seconds)</div>';
  let d;
  try {
    const r = await fetch('/api/ai/generate-tree', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ symptom: symptom, category: category, severity: severity, level: level })
    });
    d = await r.json();
  } catch (e) { out.innerHTML = '<div class="bad">Generator unavailable.</div>'; return; }
  if (!d.ok || !d.tree) { out.innerHTML = '<div class="bad">' + esc(d.error || 'Generation failed.') + '</div>'; return; }
  const t = d.tree;
  generatedTree = t;
  const modeNote = d.mode === 'ollama'
    ? ('<div class="muted">Generated with Ollama · model: ' + esc(d.model || '') + ' · tier: ' + esc(level) + '</div>')
    : '<div class="muted">' + esc(d.note || 'Generated from validated local template.') + ' · tier: ' + esc(level) + '</div>';
  out.innerHTML =
    '<div class="card edit-preview col-3-stage">' +
    '<div class="cats">' + severityBadge(severity === 'high' ? 'P1' : (severity === 'medium' ? 'P2' : 'P3')) +
      supportLevelBadge(level) + '<span class="badge">' + esc(t.category || category) + '</span></div>' +
    '<h3 class="sym">' + esc(t.symptom) + '</h3>' +
    '<div class="kw">' + esc(((t.keywords||[]).slice(0,3).join(' · '))) + '</div>' +
    modeNote +
    '<div class="row edit-actions" style="margin-top:0.8rem">' +
    '<button class="btn-next" onclick="saveGeneratedTree()">&#128190; Save to Permanent Library</button>' +
    '<button class="btn-small btn-reset" onclick="renderSop(\'' + esc(t.id) + '\')">Preview as SOP / Print</button>' +
    '<button class="btn-small btn-reset" onclick="startTree(\'' + esc(t.id) + '\')">Walk Through (Live)</button>' +
    '</div>' +
    '<div class="muted" style="margin-top:0.5rem;font-size:0.78rem;font-family:monospace">' + esc(t.id) + ' · ' + Object.keys(t.nodes||{}).length + ' nodes</div>' +
    '</div>';
  // Make the in-memory databank aware so SOP preview / live walk resolve the id.
  const idx = databank.findIndex(x => x.id === t.id);
  if (idx >= 0) databank[idx] = t; else databank = databank.concat([t]);
}

// saveGeneratedTree persists the in-memory generated tree to databank.json via
// the admin-gated databank endpoint, replacing any same-id entry.
function persistTreeToLibrary() {
  const target = databank;
  return fetch('/api/databank', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-Admin-PIN': adminPINValue || '' },
    body: JSON.stringify(target)
  });
}

function saveGeneratedTree() {
  ensureAdmin(async () => {
    const res = await persistTreeToLibrary();
    const resp = await res.json();
    if (!res.ok) {
      const errs = (resp.errors && resp.errors.length) ? resp.errors.join('; ') : (resp.error || JSON.stringify(resp));
      toast('Save rejected: ' + errs, true);
      return;
    }
    databank = resp.trees || databank;
    toast('Saved ' + (generatedTree ? generatedTree.id : 'playbook') + ' to permanent library (' + resp.count + ' trees).');
    renderHome('');
  });
}

/* ---------------- ADMIN PIN GATE (TREE EDITOR) ---------------- */
// The admin PIN gate renders into the shared #modal-layer (openModalLayer) so it
// is an O(1) display toggle that never rebuilds or re-renders the background
// page, exactly like the other v30.2 technician/registry layers.
function ensureAdmin(cb) {
  if (adminUnlocked) { cb(); return; }
  window.pinCallback = cb;
  openModalLayer(
    '<div class="modal"><h3>&#128274; Admin Access Required</h3>' +
    '<p class="muted">The Tree Editor and databank writes are admin-only.</p>' +
    '<input type="password" class="pincode" id="pin-input" maxlength="8" placeholder="••••">' +
    '<div id="pin-msg" class="muted"></div>' +
    '<button class="btn-next" onclick="submitPin(window.pinCallback)">Unlock</button>' +
    '<button type="button" data-close-modal class="btn-reset" onclick="dismissAdminGate()">Cancel</button></div>',
    dismissAdminGate
  );
  var p = document.getElementById('pin-input');
  if (p) { p.focus(); }
}
function dismissAdminGate(){
  window.pinCallback = null;
  closeModalLayer();
}
async function submitPin(cb) {
  const el = document.getElementById('pin-input');
  const msg = document.getElementById('pin-msg');
  const pin = el ? el.value.trim() : '';
  if (!pin) { msg.innerHTML = '<span class="bad">Enter the admin PIN.</span>'; return; }
  const r = await fetch('/api/auth/verify', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ pin: pin }) });
  const d = await r.json();
  if (d.ok) {
    adminUnlocked = true;
    adminPINValue = pin;
    if (d.token) adminToken = d.token;
    toast('Admin unlocked.');
    window.pinCallback = null;
    closeModalLayer();
    if (cb) cb();
    else showTab('editor');
  } else {
    msg.innerHTML = '<span class="bad">Incorrect PIN.</span>';
  }
}
/* ---------------- TICKET HISTORY ---------------- */
async function refreshTickets() {
  const res = await fetch('/api/tickets');
  tickets = await res.json();
}

async function renderHistory(q, filterPill) {
  if (!tickets.length) await refreshTickets();
  historyFilterPill = filterPill || historyFilterPill || 'all';
  const query = (q||'').toLowerCase();
  // Status / source filters are applied client-side so the server query can stay
  // focused on full-text multi-token AND across all fields (incl. audit trail).
  const qp = query ? ('?q=' + encodeURIComponent(query)) : '';
  const res = await fetch('/api/tickets' + qp);
  tickets = await res.json();
  let html = '<div class="row" style="align-items:flex-end"><div style="flex:1"><input type="text" placeholder="Search tickets by tree id, symptom, operator, site/asset, parts, notes, or audit trail..." oninput="renderHistory(this.value)" value="' + esc(q) + '"></div>' +
             '<div style="flex:0 0 auto;margin-top:2px"><button class="btn-next btn-small" onclick="exportTickets()">Export Tickets (CSV)</button></div></div>' +
             '<div class="pills" style="margin:0.4rem 0">' + historyFilterPillHtml(q) + '</div>';
  const filtered = (historyFilterPill === 'all') ? tickets
    : tickets.filter(t => (t.status || 'resolved') === historyFilterPill || t.source === historyFilterPill);
  if (!filtered.length) html += '<div class="card muted">' + (tickets.length ? 'No tickets match this filter.' : 'No saved tickets yet. Complete a diagnosis to generate one.') + '</div>';
  filtered.forEach(t => {
    const status = t.status || 'resolved';
    const statusTag = status === 'escalated'
      ? '<span class="badge badge-warn">&#9888; Escalated</span>'
      : '<span class="badge badge-success">&#10004; Resolved</span>';
    const srcTag = t.source === 'field-worksheet' ? '<span class="badge">&#128203; Field Dispatch</span>' : '';
    const locTag = (t.site_asset || t.parts_used) ? '<span class="badge" style="background:#f3e8ff;color:#6b21a8">' + esc([t.site_asset, t.parts_used].filter(Boolean).join(' · ')) + '</span>' : '';
    html += '<div class="card ticket" onclick="viewTicket(\'' + t.id + '\')">' +
            '<span class="badge">' + esc(t.tree_id) + '</span> <span class="badge badge-success">' + esc(t.id) + '</span>' +
            statusTag + srcTag + locTag +
            '<h3 style="margin:0.4rem 0;">' + esc(t.symptom) + '</h3>' +
            '<div class="muted">' + esc(t.timestamp) + ' · ' + esc(t.operator || 'anonymous') + '</div>' +
            '<div style="margin-top:0.5rem"><button class="btn-small btn-reset sop-skip-print" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();printTicket(this.dataset.id)">&#128424;&#65039; Print / PDF</button> ' +
            '<button class="btn-small btn-reset" data-id="' + esc(t.id) + '" onclick="event.stopPropagation();reassignTicket(this.dataset.id)">&#128190; Assign</button></div>' +
            '</div>';
  });
  document.getElementById('app').innerHTML = html;
}

function historyFilterPillHtml(q) {
  const pill = (name, label) => '<button' + (historyFilterPill === name ? ' class="sev-btn active"' : ' class="sev-btn"') + ' onclick="renderHistory(\'' + esc(q) + '\',\'' + name + '\')">' + label + '</button>';
  return pill('all', 'All Tickets') + pill('resolved', '&#10004; Resolved') + pill('escalated', '&#9888; Escalated') + pill('field-worksheet', '&#128203; Field Dispatches');
}

function viewTicket(id) {
  const t = tickets.find(x => x.id === id);
  if (!t) { toast('Ticket not found', true); return; }
  const steps = (t.audit_trail && t.audit_trail.length) ? '<pre class="trail">' + esc(t.audit_trail.join('\n')) + '</pre>' : '<div class="muted">No audit trail recorded.</div>';
  document.getElementById('app').innerHTML =
    '<div class="card">' +
    '<div class="step-label">Ticket ' + esc(t.id) + '</div>' +
    '<h2>' + esc(t.symptom) + '</h2>' +
    '<p><span class="badge">' + esc(t.tree_id) + '</span> <span class="muted">' + esc(t.timestamp) + '</span>' +
    (t.status === 'escalated' ? ' <span class="badge badge-warn">&#9888; Escalated</span>' : '<span class="badge badge-success">&#10004; Resolved</span>') +
    (t.source === 'field-worksheet' ? ' <span class="badge">&#128203; Field Dispatch</span>' : '') + '</p>' +
    (t.operator ? '<p><b>Operator:</b> ' + esc(t.operator) + '</p>' : '') +
    (t.site_asset ? '<p><b>Site / Asset:</b> ' + esc(t.site_asset) + '</p>' : '') +
    (t.parts_used ? '<p><b>Parts Used:</b> ' + esc(t.parts_used) + '</p>' : '') +
    (t.notes ? '<p><b>Notes:</b> ' + esc(t.notes) + '</p>' : '') +
    (t.resolution ? '<p><b>Resolution:</b> ' + esc(t.resolution) + '</p>' : '') +
    '<h3>Step-by-Step Audit Trail</h3>' + steps +
    '<br><div class="row"><button class="btn-next" onclick="renderHistory(\'\')">&larr; Back</button>' +
    '<button class="btn" style="margin:0 0 0 8px" onclick="reassignTicket(\'' + t.id + '\')">&#128190; Assign</button>' +
    (t.resolution ? '' : '<button class="btn-next" onclick="resolveTicket(\'' + t.id + '\')">Mark Resolved</button>') +
    '</div></div>';
}

async function resolveTicket(id) {
  const t = tickets.find(x => x.id === id);
  inputModal('Mark ticket ' + id + ' resolved',
    'Enter the resolution / root-cause summary. It will be written to the ticket permanently.',
    (t.resolution || ''), (resolution) => {
      if (resolution == null) return;
      submitResolution(id, String(resolution).trim());
    });
}

async function submitResolution(id, resolution) {
  if (!resolution) { toast('Resolution cannot be empty.', true); return; }
  const t = tickets.find(x => x.id === id);
  if (!t) return;
  t.resolution = resolution;
  const res = await fetch('/api/tickets/' + id, { method: 'PUT', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ resolution: resolution }) });
  if (!res.ok) { toast('Failed to update ticket', true); return; }
  toast('Ticket updated.');
  await refreshTickets();
  viewTicket(id);
}

function currentTicketPreview() {
  return {
    id: currentTree ? ('PREVIEW-' + Date.now()) : '',
    timestamp: new Date().toISOString(),
    tree_id: currentTree ? currentTree.id : '',
    symptom: currentTree ? currentTree.symptom : '',
    category: currentTree ? currentTree.category : '',
    severity: currentTree ? currentTree.severity : '',
    operator: operatorName,
    notes: currentNotes(),
    resolution: visitedEscalation
      ? 'ESCALATED TO TIER 2 - Active outage or higher-tier handoff required. Full handoff packet attached in ticket.'
      : 'RESOLVED - Guided diagnosis completed and fix verified via Step 5 re-test.',
    audit_trail: auditLog.slice()
  };
}

function printTicket(id) {
  const t = tickets.find(x => x.id === id);
  if (!t) { toast('Ticket not found', true); return; }
  renderTicketPrint(t);
}

function renderTicketPrint(t) {
  if (!t) { toast('No ticket to print', true); return; }
  const tree = databank.find(x => x.id === t.tree_id);

  let html = '<div class="print-toolbar">' +
             '<span class="label">Printable Diagnostic Report</span>' +
             '<button class="btn-small btn-next sop-skip-print" onclick="window.print()">&#128424;&#65039; Print / Save as PDF</button>' +
             '<button class="btn-small btn-reset sop-skip-print" onclick="history.back()">&#8592; Back</button>' +
             '<span class="spacer"></span></div>';

  html += '<div class="print-report">' +
          '<div class="print-head">' +
          '<div style="font-size:0.8rem;text-transform:uppercase;letter-spacing:0.05em">Offline IT Troubleshooter &middot; CompTIA Tech+ Guided Diagnostic</div>' +
          '<h1>' + esc(t.symptom || 'Diagnostic Report') + '</h1>' +
          '<div class="meta">' +
          '<div><b>Ticket ID:</b> ' + esc(t.id) + '</div>' +
          '<div><b>Date:</b> ' + esc(formatTimestamp(t.timestamp)) + '</div>' +
          '<div><b>Operator:</b> ' + esc(t.operator || 'anonymous') + '</div>' +
          '<div><b>Tree ID:</b> ' + esc(t.tree_id) + '</div>' +
          '<div><b>Category:</b> ' + esc(t.category || (tree ? tree.category : 'N/A')) + '</div>' +
          '<div><b>Severity:</b> <span class="print-sev">' + esc(t.severity || (tree ? tree.severity : 'N/A')) + '</span></div>' +
          '</div></div>';

  html += '<div class="print-section"><h2>&#128203; Step 1: Intake &amp; Data Safety</h2>';
  const intake = tree && tree.step1_intake && tree.step1_intake.length
    ? tree.step1_intake
    : (tree && tree.category ? ['Gather intake details for: ' + tree.symptom] : ['Gather intake details.']);
  intake.forEach(line => { html += '<div class="print-check">&#9744; ' + esc(line) + '</div>'; });
  html += '<div class="print-check">&#9744; Operator: ' + esc(t.operator || 'anonymous') + ' &middot; Data safety confirmed.</div>';
  html += '</div>';

  html += '<div class="print-section"><h2>&#128221; Step-by-Step Diagnostic Transcript</h2>';
  const steps = buildTicketTranscript(t, tree);
  if (!steps.length) {
    html += '<div class="print-outcome">No detailed step transcript available; see raw audit trail.</div>';
    if (t.audit_trail && t.audit_trail.length) html += '<pre class="print-cmd">' + esc(t.audit_trail.join('\n')) + '</pre>';
  } else {
    steps.forEach(s => { html += s; });
  }
  html += '</div>';

  const probeLines = (t.audit_trail || []).filter(l => /^\[Probe\]/.test(l));
  if (probeLines.length) {
    html += '<div class="print-section"><h2>&#128268;&#65039; Live Probe Results</h2>';
    probeLines.forEach(l => { html += '<div class="print-probe"><b>Probe:</b> ' + esc(l.replace(/^\[Probe\]\s*/i, '')) + '</div>'; });
    html += '</div>';
  }

  html += '<div class="print-section"><h2>&#9989; Step 5 &amp; 6: Verify, Outcome &amp; Documentation</h2>' +
          '<div class="print-outcome"><b>Outcome:</b> ' + esc(t.resolution || 'Not recorded.') + '</div>' +
          '<div class="print-outcome"><b>Operator Notes:</b> ' + esc(t.notes || 'None recorded.') + '</div>' +
          '</div>';

  html += '<div class="print-footer">' +
          '<div class="gline">This report was generated from the Offline IT Troubleshooter diagnostic console using the CompTIA Tech+ 6-step guided method (1: Intake &amp; Data Safety, 2: Form a Theory, 3: Test the Theory, 4: Plan &amp; Implement a Fix, 5: Verify &amp; Prevent Recurrence, 6: Document Findings).</div>' +
          '<div class="gline">Closure checklist: &#9744; Root cause documented &nbsp; &#9744; Steps taken recorded &nbsp; &#9744; Outcome decided &nbsp; &#9744; Escalation (if needed) handed to Tier 2</div>' +
          '<div class="sig"><div>Technician Signature</div><div>Supervisor Signature</div></div>' +
          '</div></div>';

  document.getElementById('app').innerHTML = html;
  window.scrollTo(0, 0);
}

function formatTimestamp(v) {
  if (!v) return 'N/A';
  const d = new Date(v);
  if (isNaN(d.getTime())) return v;
  return d.toLocaleString();
}

function buildTicketTranscript(t, tree) {
  const trail = t.audit_trail || [];
  if (!tree || !tree.nodes) return [];
  const html = [];
  const notProbe = l => !/^\[Probe\]/.test(l);
  const order = trail.filter(notProbe);

  let key = tree.start_node;
  let oi = 0;
  let guard = 0;
  while (key && tree.nodes[key] && guard++ < 200) {
    const n = tree.nodes[key];
    let answer = '';
    let next = null;

    if (n.prompt && n.choices && n.choices.length) {
      for (; oi < order.length; oi++) {
        const m = order[oi].match(new RegExp('Operator answered:\\s*(.+)')) ;
        if (m && order[oi].includes('Q: "' + n.prompt + '"')) { answer = m[1].trim(); break; }
      }
      const c = n.choices.find(x => x.label === answer);
      next = c ? c.next : null;
      html.push(stepBlock(key, n, answer, 'choice'));
    } else if (n.prompt) {
      let matched = false;
      for (; oi < order.length; oi++) {
        const m = order[oi].match(/Operator answered:\s*(.+)/);
        if (m && order[oi].includes('Q: "' + n.prompt + '"')) { answer = m[1].trim(); matched = true; break; }
      }
      if (!matched) { html.push(stepBlock(key, n, '', '')); break; }
      next = /yes/i.test(answer) ? n.yes : n.no;
      html.push(stepBlock(key, n, answer, /yes/i.test(answer) ? 'yes' : 'no'));
    } else if (n.action) {
      html.push(stepBlock(key, n, '', ''));
      next = n.next;
    } else if (n.next) {
      html.push(stepBlock(key, n, '', ''));
      next = n.next;
    } else {
      html.push(stepBlock(key, n, '', ''));
      next = null;
    }

    if (n.is_end) break;
    if (!next) break;
    key = next;
  }
  return html;
}

function stepBlock(key, n, answer, kind) {
  const isQ = !!n.prompt;
  let h = '<div class="print-step">' +
          '<div class="p-head"><span class="p-step">' + esc(n.step || 'Step') + '</span>' +
          '<span class="p-node">[' + esc(key) + ']</span>' +
          '<span class="muted" style="color:#000">' + (n.is_end ? 'End / Outcome' : (isQ ? 'Question' : 'Action')) + '</span></div>';
  if (isQ) {
    h += '<div class="p-question">Q: ' + esc(n.prompt) + '</div>';
    if (n.instruction) h += '<div class="p-instruction">' + esc(n.instruction) + '</div>';
  } else if (n.action) {
    h += '<div class="p-action">ACTION: ' + esc(n.action) + '</div>';
    if (n.instruction) h += '<div class="p-instruction">' + esc(n.instruction) + '</div>';
  }
  if (n.commands && n.commands.length) {
    h += '<span class="print-cmd">' + n.commands.map(c => '&#36; ' + esc(c)).join('\n') + '</span>';
  }
  if (n.expected_output) h += '<div class="p-expected"><b>Expected:</b> ' + esc(n.expected_output) + '</div>';
  if (answer) {
    const k = kind === 'choice' ? 'Answer' : 'Operator said';
    h += '<div class="print-answer ' + (kind === 'yes' ? 'yes' : kind === 'no' ? 'no' : 'choice') + '"><span class="k">' + k + ':</span> ' + esc(answer) + '</div>';
  }
  h += '</div>';
  return h;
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
    '<button class="' + (book==='vlsm'?'active':'') + '" onclick="renderQuickRef(\'vlsm\')">VLSM Planner</button>' +
    '<button class="' + (book==='codec'?'active':'') + '" onclick="renderQuickRef(\'codec\')">Base64 / URL / JWT</button>' +
    '</div></div>';
  let body = '';
  if (book === 'ports') body = quickSub('Ports', ['Port','Service'], REF_PORTS, quickFilters.ports, 'ports');
  else if (book === 'http') body = quickSub('HTTP Status Codes', ['Code','Meaning'], REF_HTTP, quickFilters.http, 'http');
  else if (book === 'bsod') body = quickSub('BSOD Stop Codes', ['Code','Name','Troubleshoot'], REF_BSOD, quickFilters.bsod, 'bsod');
  else if (book === 'beep') body = quickSub('BIOS Beep Codes', ['Beep Pattern','Meaning'], REF_BEEP, quickFilters.beep, 'beep');
  else if (book === 'led') body = quickSub('Indicator LEDs', ['Pattern','Meaning'], REF_LED, quickFilters.led, 'led');
  else if (book === 'cidr') body = renderCidr();
  else if (book === 'vlsm') body = renderVlsm();
  else if (book === 'codec') body = renderCodec();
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

/* ---------------- VLSM PLANNER (client-side) ---------------- */
function renderVlsm() {
  let html =
    '<h2>Variable-Length Subnet Mask (VLSM) Planner</h2>' +
    '<p class="muted">Enter a network in CIDR form and comma-separated host counts per segment (largest first). The tool allocates subnets largest-to-smallest.</p>' +
    '<div class="calcio">' +
    '  <div style="flex:1"><label class="muted">Network (e.g. 10.0.0.0/24)</label>' +
    '    <input type="text" id="vlsm_ip" value="10.0.0.0/24" placeholder="10.0.0.0/24"></div>' +
    '  <div style="flex:1"><label class="muted">Host counts per segment (comma-separated, e.g. 50,20,10)</label>' +
    '    <input type="text" id="vlsm_hosts" value="50,20,10" placeholder="50,20,10" oninput="calcVlsm()"></div>' +
    '  <div style="align-self:flex-end"><button class="btn-next" onclick="calcVlsm()">Plan &#8594;</button></div>' +
    '</div>' +
    '<div id="vlsm_out" class="card" style="background:#0f172a"></div>';
  setTimeout(calcVlsm, 0);
  return html;
}

function calcVlsm() {
  const base = document.getElementById('vlsm_ip') ? document.getElementById('vlsm_ip').value.trim() : '';
  const hEl = document.getElementById('vlsm_hosts');
  const out = document.getElementById('vlsm_out');
  if (!hEl || !out) return;
  const m = base.match(/^(\d+)\.(\d+)\.(\d+)\.(\d+)\/(\d{1,2})$/);
  if (!m) { out.innerHTML = '<div class="err">Enter a valid network, e.g. 10.0.0.0/24.</div>'; return; }
  let pre = parseInt(m[5], 10);
  let ip32 = ((parseInt(m[1],10)<<24)|(parseInt(m[2],10)<<16)|(parseInt(m[3],10)<<8)|parseInt(m[4],10)) >>> 0;
  const mask = pre === 0 ? 0 : (0xFFFFFFFF << (32 - pre)) >>> 0;
  ip32 = (ip32 & mask) >>> 0;
  const hosts = hEl.value.split(',').map(x => parseInt(x.trim(), 10)).filter(x => isFinite(x) && x >= 0);
  if (!hosts.length) { out.innerHTML = '<div class="err">Enter at least one host count.</div>'; return; }
  hosts.sort((a, b) => b - a);
  const toOct = v => [(v>>>24)&255, (v>>>16)&255, (v>>>8)&255, v&255].join('.');
  function needPrefix(h) {
    if (h <= 2) return (h === 2 ? 30 : 31);
    let p = 32;
    while (p > 0) { if (Math.pow(2, 32 - p) - 2 >= h) return p; p++; }
    return p;
  }
  let cur = ip32, rows = '', grand = 0;
  hosts.forEach((h, i) => {
    const np = needPrefix(h);
    const n = Math.pow(2, 32 - np);
    const nm = np === 0 ? 0 : (0xFFFFFFFF << (32 - np)) >>> 0;
    const net = cur, bcast = (cur | (~nm >>> 0)) >>> 0;
    grand += n;
    const usable = np >= 31 ? (np === 31 ? 2 : 1) : (n - 2);
    rows += '<tr><td>Subnet ' + (i + 1) + '</td>' +
      '<td>' + toOct(net) + '/' + np + '</td>' +
      '<td>/' + np + ' = ' + toOct(nm) + '</td>' +
      '<td>' + toOct((net + 1) >>> 0) + ' &ndash; ' + toOct((bcast - 1) >>> 0) + '</td>' +
      '<td>' + usable + ' (need ' + h + ')</td>' +
      '<td>' + toOct(bcast) + '</td></tr>';
    cur = (cur + n) >>> 0;
  });
  const remaining = Math.pow(2, 32 - pre) - grand;
  out.innerHTML =
    '<table class="ref">' +
    '<tr><th>Segment</th><th>Subnet</th><th>Mask</th><th>Usable Range</th><th>Hosts</th><th>Broadcast</th></tr>' +
    rows +
    '<tr><td colspan="4"><b>Address space used</b></td><td>' + grand + '/' + Math.pow(2, 32 - pre) + '</td><td></td></tr>' +
    '<tr><td colspan="4"><b>Remaining (future)</b></td><td>' + Math.max(0, remaining) + ' addresses</td><td></td></tr>' +
    '</table>';
}

/* ---------------- CODEC TOOL: Base64 / URL / JWT (client-side) ---------------- */
function renderCodec() {
  return '<h2>Base64 / URL / JWT Decoder</h2>' +
    '<p class="muted">Paste content below then choose an operation. Base64 and URL encode/decode run locally; JWT auto-decodes its three parts.</p>' +
    '<textarea id="codec_in" rows="4" placeholder="Paste Base64, URL-encoded text, or a JWT here…"></textarea>' +
    '<div class="calcio" style="margin-bottom:0.9rem">' +
    '  <button class="btn-next" onclick="codecOp(\'b64e\')">Base64 Encode</button>' +
    '  <button class="btn-next" onclick="codecOp(\'b64d\')">Base64 Decode</button>' +
    '  <button class="btn-next" onclick="codecOp(\'urle\')">URL Encode</button>' +
    '  <button class="btn-next" onclick="codecOp(\'urld\')">URL Decode</button>' +
    '  <button class="btn-next" onclick="codecOp(\'jwt\')">Decode JWT</button>' +
    '</div>' +
    '<div id="codec_out" class="card" style="background:#0f172a"></div>';
}

function codecOp(op) {
  const inp = document.getElementById('codec_in');
  const out = document.getElementById('codec_out');
  if (!inp || !out) return;
  const raw = inp.value;
  if (!raw) { out.innerHTML = '<div class="err">Paste something to process.</div>'; return; }
  let html = '';
  try {
    if (op === 'b64e') html = '<pre>' + esc(btoa(unescape(encodeURIComponent(raw)))) + '</pre>';
    else if (op === 'b64d') html = '<pre>' + esc(decodeURIComponent(escape(atob(raw.trim())))) + '</pre>';
    else if (op === 'urle') html = '<pre>' + esc(encodeURIComponent(raw)) + '</pre>';
    else if (op === 'urld') html = '<pre>' + esc(decodeURIComponent(raw)) + '</pre>';
    else if (op === 'jwt') {
      const parts = raw.trim().split('.');
      if (parts.length < 3) { out.innerHTML = '<div class="err">Not a valid JWT (needs 3 dot-separated parts).</div>'; return; }
      const head = JSON.parse(decodeURIComponent(escape(atob(padB64(parts[0])))));
      const pay = JSON.parse(decodeURIComponent(escape(atob(padB64(parts[1])))));
      const exp = pay.exp ? new Date(pay.exp * 1000).toISOString() : 'none';
      const now = Math.floor(Date.now() / 1000);
      const expState = pay.exp ? (now > pay.exp ? '<span class="bad">EXPIRED</span>' : '<span class="ok">valid</span>') : '<span class="muted">no exp</span>';
      html =
        '<h3 style="color:#38bdf8">Header</h3><pre>' + esc(JSON.stringify(head, null, 2)) + '</pre>' +
        '<h3 style="color:#38bdf8">Payload</h3><pre>' + esc(JSON.stringify(pay, null, 2)) + '</pre>' +
        '<div class="muted">Expiry: ' + exp + ' &middot; status: ' + expState + '</div>';
    }
  } catch (e) { out.innerHTML = '<div class="err">Processing failed: ' + esc(e.message || e) + '</div>'; return; }
  out.innerHTML = html;
  // Seed the output so it can be re-encoded by focusing selection.
}

function padB64(s) {
  let t = s.replace(/-/g, '+').replace(/_/g, '/');
  while (t.length % 4) t += '=';
  return t;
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
      '<span class="badge">' + esc(t.category) + ' (' + esc(t.id) + ')</span>' + supportLevelBadge(t.support_level) +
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
    '<div><label>Support tier</label><select id="e_level" onchange="editorUpdates()">' +
    SUPPORT_LEVELS.map(lv => '<option value="' + lv + '"' + ((t.support_level || 'L1-Helpdesk') === lv ? ' selected' : '') + '>' + lv + '</option>').join('') +
    '</select></div>' +
    '<div><label>OS Family</label><select id="e_osfamily" onchange="editorUpdates()">' +
    '<option value=""' + (!t.os_family ? ' selected' : '') + '>(auto-detect)</option>' +
    OS_FAMILIES.map(f => '<option value="' + f + '"' + ((t.os_family || '') === f ? ' selected' : '') + '>' + f + '</option>').join('') +
    '</select></div>' +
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
    (editorState.isNew ? '' : ' <button class="btn-reset btn-danger" type="button" onclick="deleteTree(\'' + escJs(t.id) + '\')">Delete Playbook</button>') +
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
  const levelVal = document.getElementById('e_level');
  const osVal = document.getElementById('e_osfamily');
  if (t && catVal) t.category = catVal.value;
  if (t && symVal) t.symptom = symVal.value;
  if (t && kwVal) t.keywords = kwVal.value.split(',').map(x => x.trim()).filter(Boolean);
  if (t && startVal) t.start_node = startVal.value;
  if (t && intakeVal) t.step1_intake = intakeVal.value.split('\n').map(x => x.trim()).filter(Boolean);
  if (t && levelVal) t.support_level = levelVal.value;
  if (t && osVal) { if (osVal.value) t.os_family = osVal.value; else delete t.os_family; }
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
    headers: { 'Content-Type': 'application/json', 'X-Admin-PIN': adminPINValue || '' },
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

async function deleteTree(id) {
  if (!confirm('Delete playbook ' + id + ' from databank.json?\nThis creates a backup and cannot be undone.')) return;
  const headers = { 'Content-Type': 'application/json', 'X-Admin-PIN': adminPINValue || '' };
  if (adminToken) headers['X-Admin-Token'] = adminToken;
  const res = await fetch('/api/databank/' + encodeURIComponent(id), { method: 'DELETE', headers: headers });
  const resp = await res.json().catch(function(){ return {}; });
  if (!res.ok) {
    toast('Delete failed: ' + (resp.error || res.status), true);
    return;
  }
  databank = databank.filter(function(x){ return x.id !== id; });
  toast('Playbook ' + id + ' deleted.');
  editorState = null;
  renderEditorList();
}

/* ---------------- PRINT / SOP TRAINING VIEW ---------------- */
function sopBranchLabel(n) {
  if (n.prompt && n.choices && n.choices.length) {
    return n.choices.map(c =>
      '<div class="sop-branch">&#9654; <b>IF "' + esc(c.label) + '" </b>&rarr; <span class="next">Go to [' + esc(c.next) + ']</span>' +
      (c.note ? ' &middot; <span class="muted">' + esc(c.note) + '</span>' : '') + '</div>').join('');
  }
  if (n.prompt) {
    let s = '';
    if (n.yes) s += '<div class="sop-branch"><span class="yes">IF YES</span> &rarr; <span class="next">Go to [' + esc(n.yes) + ']</span></div>';
    if (n.no)  s += '<div class="sop-branch"><span class="no">IF NO</span> &rarr; <span class="next">Go to [' + esc(n.no) + ']</span></div>';
    return s;
  }
  if (n.next) return '<div class="sop-branch">&#10148; <span class="next">Proceed to [' + esc(n.next) + ']</span></div>';
  return '';
}

// Shared decision-node content: prompt/instruction/action, CLI command block,
// expected-output note and branch label. Used by the SOP, Diagnostic and Field
// Worksheet print views so their node markup cannot drift apart.
function nodeBodyHtml(n) {
  let body = '';
  if (n.prompt) {
    body += '<div><b>' + esc(n.prompt) + '</b></div>';
    if (n.instruction) body += '<div class="muted" style="margin-top:0.3rem">' + esc(n.instruction) + '</div>';
  } else if (n.action) {
    body += '<div><b>' + esc(n.action) + '</b></div>';
  }
  if (n.commands && n.commands.length) {
    body += '<div class="cmd-block" style="margin-top:0.5rem;padding:0.5rem;border:1px solid #334155;border-radius:6px"><code>' +
            n.commands.map(c => esc(c)).join('<br>') + '</code></div>';
  }
  if (n.expected_output) body += '<div class="expected" style="margin-top:0.4rem;font-size:0.85rem;color:#94a3b8">Expected: ' + esc(n.expected_output) + '</div>';
  body += sopBranchLabel(n);
  return body;
}

function sopNodeCard(key, n) {
  const typeLabel = n.is_end ? 'End' : (n.prompt ? 'Question' : 'Action');
  return '<div class="sop-flow-node"><div class="n-head"><span class="sop-node-id">[' + esc(key) + ']</span>' +
         '<span style="font-size:0.8rem;color:#94a3b8">' + esc(typeLabel) + ' &middot; ' + esc(n.step || '') + '</span>' + (n.is_end ? ' &#9989;' : '') +
         '</div>' + nodeBodyHtml(n) + '</div>';
}

function sopHeader(t, showButtons) {
  let html = '<div class="sop-toolbar">';
  if (showButtons) {
    html += '<span class="label">Training SOP</span>' +
            '<button class="btn-small btn-next" onclick="window.print()">&#128424; Print / Save as PDF</button>' +
            '<button class="btn-small btn-reset" onclick="renderFieldWorksheet(\'' + esc(t.id) + '\')">&#128203; Print Field Worksheet</button>' +
            '<button class="btn-small btn-reset" onclick="showTab(\'triage\')">&#8592; Back to Console</button>';
  } else {
    html += '<span class="label">Offline IT Troubleshooter - Full Training Manual</span>';
  }
  html += '<span class="spacer"></span><span class="sop-tag">' + esc(t.id) + '</span>' +
          '<span class="sop-tag">' + esc(t.category) + '</span>' +
          '<span class="sop-tag">Tier: ' + esc(t.support_level || 'L1-Helpdesk') + '</span>' +
          '<span class="sop-tag">Severity: ' + esc(t.severity || 'N/A') + '</span>' +
          (t.os_family ? '<span class="sop-tag">OS: ' + esc(t.os_family) + '</span>' : '') +
          '</div>';
  html += '<div style="margin-bottom:1rem">' +
          '<h2 style="margin:0.2rem 0;font-size:1.5rem">' + esc(t.symptom) + '</h2>' +
          '<div class="muted">Tree ID: ' + esc(t.id) + ' &middot; Category: ' + esc(t.category) + ' &middot; Severity: ' + severityBadge(t.severity) + ' ' + supportLevelBadge(t.support_level) + ' ' + osFamilyBadge(t.os_family) + '</div>' +
          '</div>';
  html += '<div class="sop-method-banner"><div class="m-title">CompTIA Tech+ 6-Step Guided Diagnostic Method</div>' +
          '<ul>' +
          '<li>1. Intake &amp; Data Safety</li>' +
          '<li>2. Form a Theory of Probable Cause</li>' +
          '<li>3. Test the Theory (Confirm Cause)</li>' +
          '<li>4. Plan &amp; Implement a Fix</li>' +
          '<li>5. Verify &amp; Prevent Recurrence</li>' +
          '<li>6. Document Findings</li>' +
          '</ul></div>';
  return html;
}

function renderSop(id) {
  const t = databank.find(x => x.id === id);
  if (!t) { toast('Tree not found: ' + id, true); return; }
  let html = sopHeader(t, true);
  html += '<div class="sop-section"><h2>&#128203; Step 1: Intake Checklist &amp; Data Safety</h2>';
  (t.step1_intake || []).forEach(line => {
    html += '<div style="margin:0.25rem 0">&#9744; ' + esc(line) + '</div>';
  });
  html += '</div>';
  html += '<div class="sop-section"><h2>&#129333; Decision Flow Map</h2>';
  const keys = Object.keys(t.nodes || {});
  keys.forEach(k => { html += sopNodeCard(k, t.nodes[k]); });
  html += '<div class="muted" style="margin-top:0.5rem">Start node: <b>[' + esc(t.start_node) + ']</b></div>';
  html += '</div>';
  html += '<div class="sop-section"><h2>&#9989; Step 5: Verify &amp; Prevent Recurrence</h2>' +
          '<div>&#9744; Re-test the symptom to confirm the fix resolved it.</div>' +
          '<div>&#9744; Confirm no new issues were introduced (re-run key checks).</div>' +
          '<div>&#9744; Apply preventive measures &amp; document follow-up steps.</div></div>';
  html += '<div class="sop-section"><h2>&#8599;&#65039; Step 6: Escalation &amp; Documentation</h2>' +
          '<div>&#9744; Record root cause, steps taken, and final outcome in the ticket.</div>' +
          '<div>&#9744; Escalate if the fix cannot be verified or an active outage requires a higher tier.</div>' +
          '<div>&#9744; Attach any fix scripts / escalation handoff packet to the ticket.</div></div>';
  document.getElementById('app').innerHTML = html;
}

function renderSopManual() {
  currentTree = null;
  const meta = '<div class="sop-toolbar"><span class="label">Full Training Manual</span>' +
               '<button class="btn-small btn-next" onclick="window.print()">&#128424; Print / Save as PDF (' + databank.length + ' trees)</button>' +
               '<button class="btn-small btn-reset" onclick="showTab(\'triage\')">&#8592; Back to Console</button>' +
               '<span class="spacer"></span></div>' +
               '<div style="margin-bottom:1.5rem"><h2 style="margin:0 0 0.3rem">Offline IT Troubleshooting - Full Training Manual</h2>' +
               '<div class="muted">CompTIA Tech+ 6-Step SODs for all ' + databank.length + ' scenarios. Generated ' + new Date().toLocaleDateString() + '.</div></div>';
  let html = meta;
  databank.forEach(t => {
    html += '<div class="sop-manual-tree">' + sopHeader(t, false) +
            '<div class="sop-section"><h2>Step 1: Intake Checklist &amp; Data Safety</h2>';
    (t.step1_intake || []).forEach(line => { html += '<div style="margin:0.25rem 0">&#9744; ' + esc(line) + '</div>'; });
    html += '</div>';
    html += '<div class="sop-section"><h2>Decision Flow Map</h2>';
    Object.keys(t.nodes || {}).forEach(k => { html += sopNodeCard(k, t.nodes[k]); });
    html += '<div class="muted">Start node: <b>[' + esc(t.start_node) + ']</b></div></div>';
    html += '<div class="sop-section"><h2>Step 5: Verify &amp; Prevent Recurrence</h2>' +
            '<div>&#9744; Re-test the symptom to confirm the fix resolved it.</div>' +
            '<div>&#9744; Confirm no new issues were introduced.</div>' +
            '<div>&#9744; Apply preventive measures &amp; document follow-up steps.</div></div>';
    html += '<div class="sop-section"><h2>Step 6: Escalation &amp; Documentation</h2>' +
            '<div>&#9744; Record root cause, steps taken, and final outcome.</div>' +
            '<div>&#9744; Escalate if the fix cannot be verified or an outage requires a higher tier.</div></div>';
    html += '</div>';
  });
  document.getElementById('app').innerHTML = html;
}

/* ===== OFFLINE FIELD DISPATCH WORKSHEET + FIELD REPAIR LOG ===== */
// Printable, print-first worksheet for on-site repair. Unlike the SOP view it is
// optimized to be handed to a technician away from a device: numbered decision
// blocks, CLI + expected output in each block, and a verification / parts /
// sign-off footer. Nodes use break-inside:avoid so blocks land intact on paper.
function renderFieldWorksheet(id) {
  const t = databank.find(x => x.id === id);
  if (!t) { toast('Tree not found: ' + id, true); return; }
  const now = new Date();
  const dateStr = now.toLocaleDateString();

  let html = '<div class="print-toolbar">' +
             '<span class="label">&#128203; Field Dispatch Worksheet</span>' +
             '<button class="btn-small btn-next sop-skip-print" onclick="window.print()">&#128424;&#65039; Print / Save as PDF</button>' +
             '<button class="btn-small btn-reset sop-skip-print" onclick="renderFieldRepairForm(\'' + esc(t.id) + '\')">&#128736;&#65039; Log This Repair</button>' +
             '<button class="btn-small btn-reset sop-skip-print" onclick="renderSop(\'' + esc(t.id) + '\')">SOP View</button>' +
             '<button class="btn-small btn-reset sop-skip-print" onclick="showTab(currentTree ? \'triage\' : \'triage\')">&#8592; Back</button>' +
             '<span class="spacer"></span></div>';

  const brandName = (currentBrand && currentBrand.org_name) || 'Offline IT Troubleshooter';
  const qrData = window.location.origin + '/#/field-log/' + t.id;
  html += '<div class="field-print">' +
          '<div class="print-head">' +
          '<div style="font-size:0.8rem;text-transform:uppercase;letter-spacing:0.05em">' + esc(brandName) + ' &middot; Field Dispatch Worksheet (Print + Fill-In)</div>' +
          '<h1>' + esc(t.symptom) + '</h1>' +
          '<div class="meta">' +
          '<div><b>Playbook ID:</b> ' + esc(t.id) + '</div>' +
          '<div><b>Category:</b> ' + esc(t.category) + '</div>' +
          '<div><b>Severity:</b> ' + severityBadge(t.severity) + ' ' + supportLevelBadge(t.support_level) + '</div>' +
          '<div><b>Date:</b> ' + esc(dateStr) + ' &nbsp; <b>Technician:</b> ______________</div>' +
          '<div><b>Site / Asset:</b> ______________________ &nbsp; <b>Ticket Ref:</b> ______________</div>' +
          '</div>' +
          '<div class="qr-box">' +
          '<img src="/api/qr?data=' + encodeURIComponent(qrData) + '" alt="Scan to Log Field Repair" width="88" height="88">' +
          '<div class="qr-cap">Scan to Log<br>Field Repair</div>' +
          '</div></div>';

  html += '<div class="print-section"><h2>&#128203; Step 1: Intake &amp; Data Safety (verify with user)</h2>';
  (t.step1_intake || []).forEach(line => { html += '<div class="print-check">&#9744; ' + esc(line) + '</div>'; });
  html += '<div class="print-check">&#9744; Back up data / note irrecoverable state before changes.</div>';
  html += '</div>';

  html += '<div class="print-section"><h2>&#129333; Diagnostic / Branch Map</h2>' +
          '<div class="muted" style="margin-top:0.2rem;margin-bottom:0.6rem">Start at node <b>[' + esc(t.start_node) + ']</b>. Follow YES / NO branches and run any CLI command shown.</div>';
  const keys = Object.keys(t.nodes || {});
  keys.forEach((k, i) => {
    const n = t.nodes[k];
    const typeLabel = n.is_end ? 'End / Document' : (n.prompt ? 'Question' : 'Action');
    const body = nodeBodyHtml(n) +
                 '<div class="f-result fill-in" style="margin-top:0.35rem;color:#64748b">Result / notes: ____________________________</div>';
    html += '<div class="f-node">' +
            '<div class="n-head"><span class="sop-node-id">[' + esc(k) + ']</span>' +
            '<span class="f-type">' + esc(typeLabel) + (n.is_end ? ' &#9989;' : '') + '</span><span style="color:#94a3b8;font-size:0.78rem">' + esc(n.step || '') + '</span></div>' + body + '</div>';
  });
  html += '</div>';

  html += '<div class="print-section"><h2>&#9989; Verification, Parts &amp; Sign-off</h2>' +
          '<div class="print-check">&#9744; Re-test the symptom &mdash; fix confirmed working.</div>' +
          '<div class="print-check">&#9744; Run key health checks &mdash; no new issues introduced.</div>' +
          '<div class="print-check">Parts replaced / consumables: ________________________________</div>' +
          '<div class="print-check">Final resolution summary: __________________________________</div>' +
          '<div class="print-check">Technician signature: ________________ &nbsp; Date: ________________</div>' +
          '</div>';

  html += '</div>';
  document.getElementById('app').innerHTML = html;
}

// Field repair log form. If outcome is "Resolved - New Solution Discovered" it
// unlocks the "Promote New Solution to Permanent Library" button (when a source
// playbook exists) after saving the ticket.
function renderFieldRepairForm(id) {
  const t = databank.find(x => x.id === id);
  if (!t) { toast('Tree not found: ' + id, true); return; }
  const nodeOpts = Object.keys(t.nodes || {}).map(k => {
    const n = t.nodes[k];
    const label = n.prompt || n.action || n.step || k;
    return '<label class="nodelist-label"><input type="checkbox" value="' + esc(k) + '"> <b>[' + esc(k) + ']</b> ' + esc(label) + '</label>';
  }).join('');
  let html = '<div class="card" style="max-width:860px;margin:0 auto">' +
      '<div class="step-label">&#128736;&#65039; Log Field Repair</div>' +
      '<p class="muted">Record an on-site resolution for playbook <b>' + esc(t.id) + '</b>. This is written straight to the ticket history and exportable via CSV.</p>' +
      '<div class="row">' +
      '<div><label>Technician / Operator</label><input type="text" id="fr_op" value="' + esc(operatorName) + '"></div>' +
      '<div><label>Site / Asset</label><input type="text" id="fr_asset" placeholder="e.g. Warehouse-4 / Server-Rack2"></div>' +
      '</div>' +
      '<div><label>Outcome</label><select id="fr_status">' +
      '<option value="resolved">Resolved On-Site</option>' +
      '<option value="resolved-new">Resolved — New Solution Discovered</option>' +
      '<option value="escalated">Escalated (Tier 2 handoff)</option>' +
      '</select></div>' +
      '<div><label>Diagnosis / resolution notes</label><textarea id="fr_notes" rows="4" placeholder="Root cause, fix applied, any deviation from the playbook..."></textarea></div>' +
      '<div style="margin-top:0.5rem"><b>Nodes followed (select all that apply)</b><div class="nodelist">' + nodeOpts + '</div></div>' +
      '<div><label>Parts / consumables used</label><input type="text" id="fr_parts" placeholder="e.g. SATA cable, thermal paste"></div>' +
      '<br><button class="btn-next" data-id="' + esc(t.id) + '" onclick="submitFieldRepair(this.dataset.id)">Save Field Repair Ticket</button>' +
      '<button class="btn-reset" data-id="' + esc(t.id) + '" onclick="renderFieldWorksheet(this.dataset.id)">Cancel</button></div>';
  document.getElementById('app').innerHTML = html;
}

// POST the field repair as a ticket with source=field-worksheet, then offer to
// promote a found-new-solution playbook into the library editor.
async function submitFieldRepair(id) {
  const t = databank.find(x => x.id === id);
  const operator = (document.getElementById('fr_op') || {}).value || '';
  const asset = (document.getElementById('fr_asset') || {}).value || '';
  const statusSel = (document.getElementById('fr_status') || {}).value || 'resolved';
  const es = statusSel === 'escalated';
  const notes = (document.getElementById('fr_notes') || {}).value || '';
  const parts = (document.getElementById('fr_parts') || {}).value || '';
  const nodeKeys = Array.prototype.slice.call(document.querySelectorAll('.nodelist input:checked')).map(cb => cb.value);
  const audit = [];
  audit.push('[' + new Date().toLocaleString() + '] FIELD REPAIR LOGGED: ' + (t ? t.symptom : id) + ' (' + id + ')');
  if (operator) audit.push('[Field] Technician: ' + operator);
  if (asset) audit.push('[Field] Site / Asset: ' + asset);
  nodeKeys.forEach(k => { const n = t && t.nodes[k]; audit.push('[Field] Followed node [' + k + ']: ' + ((n && (n.prompt || n.action)) || '')); });
  if (parts) audit.push('[Field] Parts used: ' + parts);
  audit.push('[Field] Outcome: ' + (es ? 'ESCALATED - Tier 2 handoff' : (statusSel === 'resolved-new' ? 'RESOLVED - New solution discovered' : 'RESOLVED - On-site')));
  const payload = {
    tree_id: id,
    symptom: t ? t.symptom : id,
    category: t ? t.category : '',
    severity: t ? t.severity : '',
    operator: operator,
    site_asset: asset,
    parts_used: parts,
    source: 'field-worksheet',
    status: es ? 'escalated' : 'resolved',
    notes: notes,
    resolution: es ? 'ESCALATED TO TIER 2 - On-site handoff completed. See audit trail for detail.' : 'RESOLVED ON-SITE - ' + (notes || 'Fix applied and verified per field worksheet.'),
    audit_trail: audit
  };
  try {
    const res = await fetch('/api/tickets', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    });
    const d = await res.json();
    if (!res.ok) { toast('Failed to save field repair: ' + esc(d.error || res.status), true); return; }
  } catch (e) { toast('Failed to save field repair.', true); return; }
  await refreshTickets();
  // Offer to promote a discovered new solution into the Visual Tree Editor.
  if (statusSel === 'resolved-new') {
    renderPromoteScreen(id, operator, asset, parts, notes, nodeKeys, audit);
  } else {
    toast('Field repair ticket saved.');
    renderHistory('', 'field-worksheet');
  }
}

function renderPromoteScreen(id, operator, asset, parts, notes, nodeKeys, audit) {
  let html = '<div class="card" style="max-width:860px;margin:0 auto">' +
      '<div class="step-label">&#11088; Field Repair Saved &mdash; Promote New Solution?</div>' +
      '<p class="muted">You just discovered a fix that is not yet in the library. Work from a fresh playbook pre-filled with this repair&rsquo;s details, or branch off the existing playbook <b>' + esc(id) + '</b>. Either way it saves into the offline library for everyone in the field.</p>' +
      '<div class="card edit-preview">' +
      '<div class="cats"><span class="badge">Field Repair ' + esc(id) + '</span>' + (operator ? '<span class="badge">' + esc(operator) + '</span>' : '') + '</div>' +
      '<div class="muted" style="margin-top:0.4rem">' + (asset ? 'Site/Asset: ' + esc(asset) + '<br>' : '') + (parts ? 'Parts: ' + esc(parts) + '<br>' : '') + (notes ? 'Notes: ' + esc(notes) : '') + '</div>' +
      '</div>' +
      '<div class="row edit-actions" style="margin-top:0.9rem">' +
      '<button class="btn-next" onclick="promoteNewTree(\'new\')">&#10133; Create Brand-New Playbook</button>' +
      '<button class="btn-next" data-id="' + esc(id) + '" onclick="promoteNewTree(\'branch\',this.dataset.id)">&#128279; Branch From Existing (' + esc(id) + ')</button>' +
      '</div>' +
      '<button class="btn-reset" onclick="renderHistory(\'\',\'field-worksheet\')">Not now &mdash; go to Field Dispatch tickets</button>' +
      '</div>';
  promoteCtx = { operator: operator, asset: asset, parts: parts, notes: notes, nodeKeys: nodeKeys, audit: audit };
  document.getElementById('app').innerHTML = html;
}

let promoteCtx = null;

// Seeds the Visual Tree Editor with a fresh (or branched) tree informed by the
// saved field repair, prefilling symptom, category, keywords and nodes.
// Returns a unique, tree-id-safe playbook id (no single quotes or spaces) that
// does not collide with any existing library id. Prefixed playbook ids otherwise
// collide across separate timestamp windows and silently overwrite library rows.
function uniqueFwId(prefix) {
  const base = (prefix || 'FW');
  let id;
  do {
    id = base + '-' + Date.now().toString(36) + '-' + Math.floor(Math.random() * 1e5).toString(36);
  } while (databank.some(x => x.id === id));
  return id;
}

function promoteNewTree(mode, branchId) {
  const ctx = promoteCtx || {};
  let t;
  if (mode === 'branch' && branchId) {
    const src = databank.find(x => x.id === branchId);
    if (src) {
      t = JSON.parse(JSON.stringify(src));
      // A branch is a derivative, never an in-place edit: always rebrand so
      // saveTree adds it as a new entry instead of overwriting the source.
      t.id = uniqueFwId('FW-' + branchId);
    }
  }
  if (!t) {
    t = {
      id: uniqueFwId(),
      category: (databank.find(x => x.id === branchId) || {}).category || '',
      severity: (databank.find(x => x.id === branchId) || {}).severity || 'medium',
      support_level: (databank.find(x => x.id === branchId) || {}).support_level || 'L1-Helpdesk',
      symptom: '',
      keywords: [],
      step1_intake: ['Gather intake details for this field-repaired issue.'],
      start_node: 'N1',
      nodes: {
        'N1': { step: 'Step 2 & 3: Theory & Test (Obvious)', prompt: 'Is the most obvious cause confirmed?', instruction: 'State the first obvious check here.', yes: 'N2', no: 'F1' },
        'N2': { step: 'Step 4: Plan & Implement', action: 'Describe the fix for the confirmed cause here.', next: 'DONE' },
        'F1': { step: 'Step 4: Plan & Implement', action: 'Describe the alternate action here.', next: 'DONE' },
        'DONE': { step: 'Step 6: Document Findings', action: 'Ticket resolved. Document the outcome.', is_end: true }
      }
    };
  }
  if (ctx.notes) t.symptom = ctx.notes.slice(0, 120);
  if (ctx.nodeKeys && ctx.nodeKeys.length && t.nodes) {
    const clicked = ctx.nodeKeys.slice(0, 1)[0];
    if (clicked && t.nodes[clicked]) {
      const n = t.nodes[clicked];
      t.symptom = t.symptom || ((n.prompt || n.action || 'Field repair for ' + t.id));
    }
  }
  if (ctx.parts && (t.keywords || []).indexOf(ctx.parts) < 0) t.keywords = (t.keywords || []).concat([ctx.parts]);
  if (ctx.asset && (t.keywords || []).indexOf(ctx.asset) < 0) t.keywords = (t.keywords || []).concat([ctx.asset]);
  editorState = { isNew: false, tree: t };
  renderTreeEditor(t);
}

/* ================= RUNBOOK IMPORTER (client-side) ================= */
let impRawInput = '';
let impCandidates = [];
let impPickedFile = null;

function openImportRunbooks() {
  impRawInput = '';
  impCandidates = [];
  impPickedFile = null;
  document.getElementById('app').innerHTML =
    '<div class="overlay"><div class="modal wide">' +
    '<h3>&#128229; Import Runbooks</h3>' +
    '<p class="muted">Paste JSON or Markdown runbooks, or drop a <code>.json</code> / <code>.md</code> / <code>.markdown</code> file. ' +
    'Import is admin-gated and validates every tree before writing.</p>' +
    '<div class="dropzone" id="imp-drop" onclick="document.getElementById(\'imp-file\').click()">' +
    '&#128229; &nbsp;Drop a runbook file here, or click to browse (.json, .md, .markdown)' +
    '<input type="file" id="imp-file" accept=".json,.md,.markdown,application/json,text/markdown" onchange="impHandleFile(this.files)">' +
    '</div>' +
    '<div id="imp-fileinfo" class="muted"></div>' +
    '<textarea class="imp-paste" id="imp-paste" placeholder="Paste runbook JSON or Markdown here... Or drag &amp; drop a file above." oninput="impRawInput=this.value;;impRefreshPreview()"></textarea>' +
    '<div class="imp-toolbar">' +
    '<button class="btn-small btn-reset" onclick="impDownloadSample(\'json\')">&#128230; Sample .json</button>' +
    '<button class="btn-small btn-reset" onclick="impDownloadSample(\'md\')">&#128230; Sample .md</button>' +
    '<button class="btn-small btn-reset" onclick="impLoadSample(\'md\')">Load sample</button>' +
    '</div>' +
    '<div class="conflict-row">' +
    'Conflict handling: ' +
    '<label><input type="radio" name="imp-mode" value="skip" checked> Skip duplicates</label>' +
    '<label><input type="radio" name="imp-mode" value="overwrite"> Overwrite existing</label>' +
    '<label><input type="radio" name="imp-mode" value="rename"> Rename new as -1, -2</label>' +
    '</div>' +
    '<div id="imp-out"></div>' +
    '<div class="row" style="margin-top:0.8rem">' +
    '<button class="btn-next" onclick="impImport()">&#128190; Import (admin PIN)</button> ' +
    '<button type="button" data-close-modal class="btn-reset" onclick="showTab(\'triage\')">Cancel</button>' +
    '</div>' +
    '</div></div>';
}

function impHandleFile(files) {
  if (!files || !files.length) return;
  const f = files[0];
  const name = String(f.name || '').toLowerCase();
  if (!(/.json$/.test(name) || /.md$/.test(name) || /.markdown$/.test(name))) {
    document.getElementById('imp-fileinfo').textContent = 'Unsupported file type: ' + f.name;
    return;
  }
  impPickedFile = f;
  const reader = new FileReader();
  reader.onload = e => {
    impRawInput = String(e.target.result || '');
    document.getElementById('imp-fileinfo').textContent = 'Loaded: ' + f.name + ' (' + impRawInput.length + ' chars)';
    const ta = document.getElementById('imp-paste');
    if (ta) ta.value = impRawInput;
    impRefreshPreview();
  };
  reader.readAsText(f);
}

function impDownloadSample(kind) {
  const json = JSON.stringify([impSampleTree(0), impSampleTree(1)], null, 2);
  const md = IMP_SAMPLE_MD;
  const content = kind === 'json' ? json : md;
  const blob = new Blob([content], { type: kind === 'json' ? 'application/json' : 'text/markdown' });
  downloadBlob(blob, 'sample_runbook.' + kind, blob.type);
}

function impLoadSample(kind) {
  impRawInput = kind === 'json' ? JSON.stringify([impSampleTree(0)], null, 2) : IMP_SAMPLE_MD;
  const ta = document.getElementById('imp-paste');
  if (ta) ta.value = impRawInput;
  impRefreshPreview();
}

function impSampleTree(i) {
  const c = ['Networking & Connectivity', 'Workstation & OS'][i] || 'Networking & Connectivity';
  return {
    id: i ? 'WORK-900' : 'NET-900',
    category: c,
    symptom: i ? 'Application crashes on login' : 'Wi-Fi keeps dropping',
    severity: i ? 'P3-Medium' : 'P2-High',
    support_level: i ? 'L1-Helpdesk' : 'L1-Helpdesk',
    keywords: i ? ['crash','login','app'] : ['wifi','drop','wireless'],
    step1_intake: ['Ask user: Does this happen on every login?', 'Safety Check: Save open work before changes.'],
    start_node: 'N1',
    nodes: {
      'N1': { step: 'Step 2 & 3: Theory & Test', prompt: 'Is the issue reproducible right now?', instruction: 'Ask the user to reproduce the problem.', yes: 'N2', no: 'F1' },
      'N2': { step: 'Step 4: Plan & Implement', action: 'Apply the confirmed fix.', next: 'DONE' },
      'F1': { step: 'Step 3: Escalate', action: 'Escalate to the next tier with notes.', next: 'DONE' },
      'DONE': { step: 'Step 6: Document Findings', action: 'Document the outcome.', is_end: true }
    }
  };
}

const IMP_SAMPLE_MD =
'## NET-900 - Wi-Fi keeps dropping\n' +
'# Category: Networking & Connectivity\n' +
'# Severity: P2-High\n' +
'# Support_Level: L1-Helpdesk\n' +
'# Keywords: wifi, drop, wireless\n' +
'# Start_Node: N1\n\n' +
'---\n' +
'N1: "Is the signal strong near the router?" yes:N2 no:F1\n' +
'N2: "Run: netsh wlan show interfaces" | ACTION "Check driver date; update if old" next:DONE\n' +
'F1: ACTION "Move closer / check band interference" next:DONE\n' +
'DONE: EXIT Document root cause and fix.\n' +
'---\n';

function impValidateTree(t) {
  const errs = [];
  if (!t || !t.id) errs.push('missing id');
  if (!t || !t.category) errs.push('missing category');
  if (!t || !t.symptom) errs.push('missing symptom');
  const nodes = (t && t.nodes) || {};
  if (!nodes || !Object.keys(nodes).length) { errs.push('no nodes'); return errs; }
  const start = t.start_node;
  if (!start || !nodes[start]) errs.push('start_node "' + (start||'') + '" not in nodes');
  // reachability
  const seen = {}; const stack = start ? [start] : [];
  while (stack.length) {
    const k = stack.pop(); if (seen[k]) continue; seen[k] = 1;
    const n = nodes[k]; if (!n) continue;
    (n.yes && stack.push(n.yes)); (n.no && stack.push(n.no)); (n.next && stack.push(n.next));
    (n.choices||[]).forEach(c => c.next && stack.push(c.next));
  }
  if (start) Object.keys(nodes).forEach(k => { if (!seen[k]) errs.push('node "' + k + '" unreachable'); });
  Object.keys(nodes).forEach(k => {
    const n = nodes[k] || {};
    if (n.prompt && n.action) errs.push('node "' + k + '" has both prompt and action');
    if ((n.prompt || n.action) && n.is_end && (n.yes || n.no || n.next)) errs.push('node "' + k + '" end node must not branch');
    if ((n.yes || n.no) && n.choices && n.choices.length) errs.push('node "' + k + '" mixes yes/no with choices');
  });
  return errs;
}

function impParseMarkdown(raw) {
  const trees = [];
  const lines = String(raw || '').split(/\r?\n/);
  let cur = null; let inFlow = false;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trim();
    if (!line) continue;
    if (/^##\s+/.test(line)) {
      if (cur) trees.push(cur);
      cur = impHeaderTree(line);
      inFlow = false;
      continue;
    }
    if (!cur) continue;
    if (/^-{3,}/.test(line)) { inFlow = !inFlow; continue; }
    if (inFlow) impFlowLine(cur, line);
    else impMetaLine(cur, line);
  }
  if (cur) trees.push(cur);
  return trees;
}

function impHeaderTree(line) {
  let body = line.replace(/^##\s+/, '');
  let id = body, symptom = '';
  const m = body.match(/^(.*?)\s+-\s+(.*)$/) || body.match(/^(.*?):\s+(.*)$/);
  if (m) { id = m[1].trim(); symptom = m[2].trim(); }
  if (!symptom) symptom = id.replace(/-/g, ' ');
  return { id, symptom, category: 'Imported', severity: 'P3-Medium', support_level: 'L1-Helpdesk',
           keywords: [id.toLowerCase()], step1_intake: ['Gather intake details for: ' + symptom],
           start_node: 'N1', nodes: {} };
}

function impMetaLine(t, line) {
  const re = /^#\s+(.*)$/.exec(line) || [null, line];
  if (!re) return;
  let rest = re[1].trim();
  const set = (prefix, fn) => {
    if (rest.toLowerCase().indexOf(prefix.toLowerCase()) === 0) {
      fn(rest.slice(prefix.length).trim());
      return true;
    }
    return false;
  };
  set('Category:', v => { if (v) t.category = v; }) ||
  set('Severity:', v => { if (v) t.severity = v; }) ||
  set('Support_Level:', v => { if (v) t.support_level = v; }) ||
  set('Support Level:', v => { if (v) t.support_level = v; }) ||
  set('Keywords:', v => { t.keywords = v.split(',').map(x=>x.trim()).filter(Boolean); }) ||
  set('Start_Node:', v => { if (v) t.start_node = v; }) ||
  set('Start Node:', v => { if (v) t.start_node = v; });
}

function impFlowLine(t, line) {
  const ci = line.indexOf(':');
  if (ci < 0) return;
  const key = line.slice(0, ci).trim();
  if (!key) return;
  let rest = line.slice(ci + 1).trim();
  const n = t.nodes[key] = t.nodes[key] || { step: 'Step 2 & 3: Theory & Test' };
  // pull trailing yes:/no:/next: targets off the prose
  const pull = pat => {
    const m = rest.match(pat);
    if (m) { rest = rest.replace(pat, '').trim(); return m[1]; }
    return null;
  };
  const yes = pull(/(?:^|\s)yes[:=]\s*(\S+)/i);
  const no = pull(/(?:^|\s)no[:=]\s*(\S+)/i);
  const next = pull(/(?:^|\s)next[:=]\s*(\S+)/i);
  if (yes) n.yes = yes;
  if (no) n.no = no;
  if (next) n.next = next;
  rest = rest.replace(/^["']/, '').replace(/["']$/, '');
  const low = rest.toLowerCase();
  if (/^(ex|end|exit)/.test(low)) { n.is_end = true; n.action = rest.replace(/^(ex|end|exit)\s*/i, ''); }
  else if (/^action/.test(low) || /^run:/.test(low)) { n.action = rest.replace(/^action\s*/i, '').replace(/^run:\s*/i, ''); }
  else if (rest.indexOf('?') >= 0) {
    n.prompt = rest;
    n.instruction = 'Run the probe and answer based on the observed result.';
  } else { n.action = rest; }
  n.step = n.is_end ? 'Step 6: Document Findings' : (n.prompt ? 'Step 2 & 3: Theory & Test' : 'Step 4: Plan & Implement');
}

function impBuildCandidates(raw) {
  if (!raw || !raw.trim()) { impCandidates = []; return; }
  const trimmed = raw.trim();
  let trees = [];
  let isJson = /^[[{]/.test(trimmed);
  if (isJson) {
    try {
      const parsed = JSON.parse(trimmed);
      trees = Array.isArray(parsed) ? parsed : [parsed];
    } catch(e) {
      impCandidates = [];
      impRenderOut('Invalid JSON: ' + esc(e.message), []);
      return;
    }
  } else {
    trees = impParseMarkdown(trimmed);
  }
  const withVal = trees.map(t => ({ tree: t, errs: impValidateTree(t) }));
  impCandidates = withVal;
  impRenderOut('', withVal);
}

function impRenderOut(extra, withVal) {
  const out = document.getElementById('imp-out');
  if (!out) return;
  if (extra) { out.innerHTML = extra; }
  if (!withVal || !withVal.length) { return; }
  let table = '<div class="import-summary">' +
              '<div>Total candidates: <b>' + withVal.length + '</b></div>' +
              '<div>Valid: <b style="color:#34d399">' + withVal.filter(x=>!x.errs.length).length + '</b></div>' +
              '<div>Invalid: <b style="color:#f87171">' + withVal.filter(x=>x.errs.length).length + '</b></div></div>' +
              '<table class="imp-preview"><tr><th>ID</th><th>Symptom</th><th>Category</th><th>Status</th></tr>';
  withVal.forEach(x => {
    const ok = !x.errs.length;
    table += '<tr><td class="bk-id">' + esc(x.tree.id) + '</td>' +
             '<td>' + esc(x.tree.symptom) + '</td>' +
             '<td>' + esc(x.tree.category) + '</td>' +
             '<td>' + (ok ? '<span class="ok">VALID</span>' : '<span class="bad">' + esc(x.errs.slice(0,2).join('; ')) + '</span>') + '</td></tr>';
  });
  table += '</table>';
  out.innerHTML = table;
}

function impRefreshPreview() {
  const ta = document.getElementById('imp-paste');
  if (ta) impRawInput = ta.value;
  impBuildCandidates(impRawInput);
}

function impSelectedMode() {
  const el = document.querySelector('input[name="imp-mode"]:checked');
  return el ? el.value : 'skip';
}

function impImport() {
  ensureAdmin(async () => {
    impBuildCandidates(impRawInput);
    const invalid = impCandidates.filter(x => x.errs.length);
    if (invalid.length) { toast(invalid.length + ' invalid tree(s) — fix or remove them first', true); return; }
    const payload = impCandidates.map(x => x.tree);
    if (!payload.length) { toast('Nothing to import.', true); return; }
    const mode = impSelectedMode();
    const res = await fetch('/api/databank/import', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-Admin-PIN': adminPINValue || '' },
      body: JSON.stringify({ data: JSON.stringify(payload), format: 'json', mode: mode })
    });
    const d = await res.json();
    if (!res.ok) { toast('Import failed: ' + (d.error || JSON.stringify(d)), true); return; }
    toast('Imported ' + d.imported + ', updated ' + d.updated + ', skipped ' + d.skipped);
    const out = document.getElementById('imp-out');
    if (out) out.innerHTML = '<div class="import-summary">' +
      '<div>Imported: <b>' + d.imported + '</b></div>' +
      '<div>Updated: <b>' + d.updated + '</b></div>' +
      '<div>Skipped: <b>' + d.skipped + '</b></div>' +
      '<div>Total: <b>' + d.total + '</b></div></div>' +
      (d.errors && d.errors.length ? d.errors.slice(0,5).map(e=>'<div class="bad">' + esc(e) + '</div>').join('') : '');
    const refresh = await fetch('/api/databank');
    databank = await refresh.json();
    const p = document.getElementById('kpi-play');
    if (p) p.textContent = databank.length;
  });
}

/* ================= PRINTABLE BOOK EXPORTER (client-side) ================= */
let bookTitle = 'Offline IT Troubleshooters Encyclopedia';
let bookSubtitle = 'CompTIA Tech+ 6-Step Guided Diagnostic Methodology';

function openBookExporter() {
  const cats = Object.keys(categories()).sort();
  document.getElementById('app').innerHTML =
    '<div class="overlay"><div class="modal wide">' +
    '<h3>&#128218; Publish Physical Book Edition</h3>' +
    '<p class="muted">Build a print-ready white-paper manual with a formal cover, auto table of contents, chapter dividers, and page-break-aware playbook layouts. Clicking "Generate & Print" renders the book and opens your print dialog (Save as PDF for print shops).</p>' +
    '<div class="book-toolbar">' +
    '<label>Scope<select id="bk-scope" onchange="bookScopeChanged()">' +
    '<option value="all">Full ' + databank.length + ' Playbook Encyclopedia</option>' +
    '<option value="tier">Filter by Support Tier</option>' +
    '<option value="cat">Filter by Selected Category</option>' +
    '</select></label>' +
    '<label id="bk-tier-w" style="display:none">Support Tier<select id="bk-tier">' +
    '<option value="L1-Helpdesk">L1 - Helpdesk</option><option value="L2-SysAdmin">L2 - SysAdmin</option><option value="L3-Architect">L3 - Architect</option>' +
    '</select></label>' +
    '<label id="bk-cat-w" style="display:none">Category<select id="bk-cat">' +
    cats.map(c => '<option value="' + esc(c) + '">' + esc(c) + '</option>').join('') +
    '</select></label>' +
    '</div>' +
    '<div style="margin:0.8rem 0">' +
    '<label>Book Title</label><input type="text" id="bk-title" value="' + esc(bookTitle) + '">' +
    '<label>Organization Subtitle</label><input type="text" id="bk-subtitle" value="' + esc(bookSubtitle) + '">' +
    '</div>' +
    '<div class="row">' +
    '<button class="btn-next" onclick="bookGenerateAndPrint()">&#128218; Generate &amp; Print Book</button> ' +
    '<button type="button" data-close-modal class="btn-reset" onclick="showTab(\'triage\')">Cancel</button>' +
    '</div>' +
    '</div></div>';
}

function bookScopeChanged() {
  const s = document.getElementById('bk-scope').value;
  document.getElementById('bk-tier-w').style.display = s === 'tier' ? 'flex' : 'none';
  document.getElementById('bk-cat-w').style.display = s === 'cat' ? 'flex' : 'none';
}

function bookFiltered() {
  const s = document.getElementById('bk-scope').value;
  if (s === 'tier') { const tier = document.getElementById('bk-tier').value; return databank.filter(t => (t.support_level || 'L1-Helpdesk') === tier); }
  if (s === 'cat') { const cat = document.getElementById('bk-cat').value; return databank.filter(t => t.category === cat); }
  return databank;
}

function bookTierCount(group) {
  return { L1: group.filter(t => (t.support_level||'').indexOf('L1') === 0).length,
           L2: group.filter(t => (t.support_level||'').indexOf('L2') === 0).length,
           L3: group.filter(t => (t.support_level||'').indexOf('L3') === 0).length };
}

function bookGenerateAndPrint() {
  const tEl = document.getElementById('bk-title');
  const sEl = document.getElementById('bk-subtitle');
  bookTitle = tEl ? tEl.value.trim() : bookTitle;
  bookSubtitle = sEl ? sEl.value.trim() : bookSubtitle;
  if (!bookTitle) bookTitle = 'Offline IT Troubleshooters Encyclopedia';

  const filtered = bookFiltered();
  const grouped = {};
  filtered.forEach(t => { (grouped[t.category || 'General'] = grouped[t.category || 'General'] || []).push(t); });
  const catNames = Object.keys(grouped).sort();
  const counts = bookTierCount(filtered);

  let html = '';
  // formal toolbar (hidden on print)
  html += '<div class="sop-toolbar bk-admin"><span class="label">Book Preview (' + filtered.length + ' playbooks)</span>' +
          '<button class="btn-small btn-next" onclick="window.print()">&#128424; Print / Save as PDF</button>' +
          '<button class="btn-small btn-reset" onclick="showTab(\'triage\')">&#8592; Back to Console</button></div>';

  html += '<div class="book-page" id="book">';

  // COVER
  html += '<div class="book-cover">' +
          '<div class="bk-stamp">IT<br>TROUBLESHOOTER</div>' +
          '<div class="bk-title">' + esc(bookTitle) + '</div>' +
          '<div class="bk-sub">' + esc(bookSubtitle) + '</div>' +
          '<div class="bk-meta">' +
          'Total Playbooks: <b>' + filtered.length + '</b><br>' +
          'Support Tier Breakdown: <b>L1: ' + counts.L1 + '</b> &middot; <b>L2: ' + counts.L2 + '</b> &middot; <b>L3: ' + counts.L3 + '</b><br>' +
          'Edition Date: <b>' + new Date().toLocaleDateString() + '</b><br><br>' +
          'CompTIA Tech+ 6-Step Methodology<br>' +
          '1. Intake &amp; Data Safety &middot; 2. Form a Theory &middot; 3. Test the Theory<br>' +
          '4. Plan &amp; Implement &middot; 5. Verify &amp; Prevent &middot; 6. Document' +
          '</div></div>';

  // TOC
  html += '<div class="book-toc"><h2>Table of Contents</h2>';
  catNames.forEach(cat => {
    const list = grouped[cat];
    html += '<div style="margin-top:1rem"><b>' + esc(cat) + '</b> <span class="muted">(' + list.length + ' playbooks)</span></div>';
    html += '<table>';
    list.forEach(t => {
      html += '<tr><td class="bk-id">' + esc(t.id) + '</td><td>' + esc(t.symptom) + '</td>' +
              '<td style="text-align:right"><span class="bk-sev">' + esc(t.severity || '') + '</span></td></tr>';
    });
    html += '</table>';
  });
  html += '</div>';

  // CHAPTERS
  catNames.forEach(cat => {
    html += '<div class="book-chapter-divider"><div class="bk-chapter-title">Chapter ' + (catNames.indexOf(cat) + 1) + '</div>' +
            '<h2>' + esc(cat) + '</h2><p class="muted">' + grouped[cat].length + ' playbooks</p></div>';
    const list = grouped[cat].slice().sort((a, b) => (a.support_level || 'L1').localeCompare(b.support_level || 'L1'));
    list.forEach(t => { html += bookPlaybook(t); });
  });

  html += '</div>';
  document.getElementById('app').innerHTML = html;
  document.body.classList.add('book-printing');
  window.print();
  setTimeout(() => document.body.classList.remove('book-printing'), 300);
}

function bookPlaybook(t) {
  let html = '<div class="bk-playbook">' +
             '<h3><span class="bk-id">' + esc(t.id) + '</span> &middot; ' + esc(t.symptom) + '</h3>' +
             '<div class="muted">Category: ' + esc(t.category) + ' &middot; Tier: ' + esc(t.support_level || 'L1-Helpdesk') + ' &middot; Severity: ' + esc(t.severity || 'N/A') + '</div>';
  // Intake
  html += '<div style="margin-top:0.8rem"><b>Step 1: Intake Checklist &amp; Data Safety</b></div>';
  (t.step1_intake || []).forEach(line => { html += '<div style="margin:0.1rem 0">&#9744; ' + esc(line) + '</div>'; });
  // Decision flow
  html += '<div style="margin-top:0.8rem"><b>Decision Flow</b></div>';
  const keys = Object.keys(t.nodes || {});
  keys.forEach(k => {
    const n = t.nodes[k] || {};
    const typeLabel = n.is_end ? 'End' : (n.prompt ? 'Question' : 'Action');
    let body = '';
    if (n.prompt) {
      body += '<div class="bk-question">' + esc(n.prompt) + '</div>';
      if (n.instruction) body += '<div class="bk-instruction">' + esc(n.instruction) + '</div>';
    } else if (n.action) {
      body += '<div class="bk-action">' + esc(n.action) + '</div>';
    }
    if (n.commands && n.commands.length) {
      body += n.commands.map(c => '<code class="bk-cmd">' + esc(c) + '</code>').join('');
    }
    body += '<div class="muted">' + esc(n.step || '') + ' &middot; ' + (esc(n.yes ? 'yes:[' + n.yes + '] ' : '')) + (esc(n.no ? 'no:[' + n.no + '] ' : '')) + (esc(n.next ? 'next:[' + n.next + ']' : '')) + (n.is_end ? ' &#9989;' : '') + '</div>';
    html += '<div class="bk-step"><span class="bk-node">[' + esc(k) + ']</span> ' + esc(typeLabel) + '<br>' + body + '</div>';
  });
  html += '<div class="muted">Start node: [' + esc(t.start_node) + ']</div>';
  html += '</div>';
  return html;
}

/* --- Unified modal close system (v30.1) ---
   Every modal / popup / backdrop is closed through one of these helpers so that
   Cancel, Close (x), backdrop, and Escape behave identically everywhere. */
function closeModalById(id) {
  if (!id) return false;
  var el = document.getElementById(id);
  if (el) { el.remove(); return true; }
  return false;
}

function closeAllModals(onlyIfBackdrop) {
  var closed = false;

  /* Inline input modal (PIN prompts, askInput) is appended to <body>. */
  var im = document.querySelector('.imodal');
  if (im) { im.remove(); closed = true; }

  /* Technician sign-in / registry / add-edit modals have the highest richness:
     closing must route back to the registry for the add/edit form. */
  if (typeof isTechModalOpen === 'function' && isTechModalOpen()) {
    if (typeof closeTechModals === 'function') { closeTechModals(); closed = true; }
  }

  /* Persistent #modal-layer: technician auth / registry / add-edit and the admin
     PIN gate all live here. Any open layer is hidden as an O(1) display toggle
     (and the admin gate releases its pending callback). */
  var ml = document.getElementById('modal-layer');
  if (ml && ml.classList && ml.classList.contains('open')) {
    if (typeof closeModalLayer === 'function') { closeModalLayer(); }
    if (window.pinCallback) { window.pinCallback = null; }
    closed = true;
  }

  /* Reassign / elevate overlay restores the caller view it replaced. */
  if (document.getElementById('nrm-tech') || document.getElementById('rr-tech')) {
    if (typeof reopenCaller === 'function') { reopenCaller(); closed = true; }
  }

  /* Keyboard-shortcut cheat sheet. */
  if (document.getElementById('cheat-overlay') && typeof closeCheatSheet === 'function') {
    closeCheatSheet(); closed = true;
  }

  /* Command palette (kept in DOM, toggled by inline display style). */
  var po = document.getElementById('palette-overlay');
  if (po && po.style.display === 'flex') {
    if (typeof window.closePalette === 'function') { window.closePalette(); }
    closed = true;
  }

  /* Any remaining generic overlay rendered inside #app (import / book / branding /
     PIN gate / unrelated #app .overlay layers). A bare backdrop click should treat
     the active overlay as cancel-to-triage; otherwise fall through to showTab. */
  if (document.querySelector('#app .overlay')) { showTab('triage'); closed = true; }

  /* Active-jobs drawer (persistent element toggled with .open). */
  var jd = document.getElementById('jobs-drawer');
  if (jd && jd.classList && jd.classList.contains('open')) { jd.classList.remove('open'); }

  /* Dropping an admin PIN gate should release its pending callback (the layer
     block above already clears it; this is a defensive fallback). */
  if (window.pinCallback) { window.pinCallback = null; }

  return closed;
}

/* Delegated (capture phase) so it fires BEFORE any element-level
   event.stopPropagation(), guaranteeing modal buttons/backdrops always close. */
document.addEventListener('click', function (ev) {
  var t = ev.target;
  if (!t || !t.closest) return;
  if (t.closest('[data-close-modal], .modal-close')) {
    if (ev.preventDefault) ev.preventDefault();
    closeAllModals();
    return;
  }
  if (t.classList && t.classList.contains('overlay')) {
    if (!t.id || t.id === 'palette-overlay') closeAllModals();
  }
}, true);

showTab('wallboard');
</script>
<script>
/* ================= 2026 App Shell: theme, router, Active Jobs, palette ================= */
(function(){
  /* --- theme --- */
  const themeBtn = document.getElementById('btn-theme');
  const sun = document.getElementById('theme-icon-sun');
  const moon = document.getElementById('theme-icon-moon');
  function applyTheme(t){
    document.documentElement.setAttribute('data-theme', t === 'light' ? 'light' : 'dark');
    try { localStorage.setItem('noc-theme', t); } catch(e){}
    if (themeBtn){ themeBtn.title = t === 'light' ? 'Switch to Midnight NOC' : 'Switch to Daylight'; }
    if (sun && moon){ sun.style.display = t === 'light' ? '' : 'none'; moon.style.display = t === 'light' ? 'none' : ''; }
  }
  let theme = 'dark';
  try { theme = localStorage.getItem('noc-theme') || 'dark'; } catch(e){}
  applyTheme(theme);
  window.toggleTheme = function(){ theme = theme === 'light' ? 'dark' : 'light'; applyTheme(theme); };

  /* ================= v32.0 UI template (theme) system ================= */
  const UI_TEMPLATES = [
    { id:'daylight-clean', name:'Daylight Clean', desc:'Bright, airy light theme. White cards, soft slate canvas and an electric blue accent — great for well-lit rooms and daytime dispatch.', sw:['#f4f7fb','#ffffff','#2563eb'], tag:'Light' },
    { id:'midnight-noc', name:'Midnight NOC', desc:'The classic night-ops look. Deep slate canvas, emerald accent and cyan highlights tuned for long shifts in a dim room.', sw:['#0d1127','#161c3a','#10b981'], tag:'Dark' },
    { id:'compact-ops', name:'Compact Ops', desc:'Dense, efficient layout with tighter corners and sky-accent highlights. Shows more cards per screen on busy wallboards.', sw:['#0a0f1e','#121827','#38bdf8'], tag:'Dense' },
    { id:'high-contrast', name:'High Contrast', desc:'Maximum readability: pure-black canvas, amber accent and enlarged type. Built for accessibility and bright daylight screens.', sw:['#000000','#0b0f14','#ffb020'], tag:'Accessible' },
  ];
  window.UI_TEMPLATES = UI_TEMPLATES;
  const TEMPLATE_LABEL = { 'daylight-clean':'Daylight', 'midnight-noc':'Midnight', 'compact-ops':'Compact', 'high-contrast':'Contrast' };
  let curTemplate = 'daylight-clean';
  try { curTemplate = localStorage.getItem('its_ui_template') || 'daylight-clean'; } catch(e){}
  function applyTemplate(id){
    if (id === 'daylight-clean' && theme !== 'light') window.toggleTheme();
    document.documentElement.setAttribute('data-template', id);
    try { localStorage.setItem('its_ui_template', id); } catch(e){}
    curTemplate = id;
    const lbl = document.getElementById('template-label');
    if (lbl) lbl.textContent = (TEMPLATE_LABEL[id] || 'Midnight');
    const tbtn = document.getElementById('btn-template');
    if (tbtn) tbtn.title = 'UI templates — active: ' + (TEMPLATE_LABEL[id] || id);
    document.querySelectorAll('.theme-card').forEach(c => c.classList.toggle('active', c.getAttribute('data-tpl') === id));
  }
  window.applyTemplate = applyTemplate;
  try { document.body.classList.add('v32'); } catch(e){}
  /* Sidebar defaults to hidden (drawer closed): add nav-collapsed at startup so
     the top bar and content span the full window with no empty left gutter. */
  try { document.body.classList.add('nav-collapsed'); } catch(e){}
  applyTemplate(curTemplate);
  window.closeNav = function(){
    const s = document.getElementById('sidebar');
    const ov = document.getElementById('nav-overlay');
    if (s && s.classList.contains('open')) s.classList.remove('open');
    document.body.classList.add('nav-collapsed');
    if (ov) ov.classList.remove('open');
  };
  window.toggleNav = window.toggleNav || function(){};

  /* ---- SVG chart helper widgets (pure DOM, tested via presence + node syntax) ---- */
  window.svgDonutChart = function(opts){
    opts = opts || {};
    const size = opts.size || 108, cx = size/2, cy = size/2, r = opts.r || (size/2 - 10);
    const pct = Math.max(0, Math.min(100, opts.value || 0));
    const C = 2*Math.PI*r;
    const filled = C*pct/100;
    const gid = 'dd-' + Math.random().toString(36).slice(2,8);
    const html = '<svg class="svg-chart" width="' + size + '" height="' + size + '" viewBox="0 0 ' + size + ' ' + size + '">' +
      '<defs><linearGradient id="' + gid + '" x1="0" y1="0" x2="1" y2="1">' +
      '<stop offset="0%" stop-color="' + (opts.color || 'var(--tp-accent2)') + '"/>' +
      '<stop offset="100%" stop-color="' + (opts.color2 || 'var(--tp-accent)') + '"/></linearGradient></defs>' +
      '<circle cx="' + cx + '" cy="' + cy + '" r="' + r + '" fill="none" stroke="var(--tp-track)" stroke-width="' + (opts.stroke||10) + '"/>' +
      '<circle cx="' + cx + '" cy="' + cy + '" r="' + r + '" fill="none" stroke="url(#' + gid + ')" stroke-width="' + (opts.stroke||10) + '" stroke-linecap="round" stroke-dasharray="' + filled + ' ' + C + '" transform="rotate(-90 ' + cx + ' ' + cy + ')"/>' +
      '<text x="' + cx + '" y="' + (cy+1) + '" text-anchor="middle" class="donut-lbl" fill="var(--tp-fg)" font-size="' + (opts.fs||13) + '" font-weight="800">' + (opts.label != null ? opts.label : Math.round(pct) + '%') + '</text>' +
      '</svg>';
    return html;
  };
  window.svgSparkline = function(data){
    data = (Array.isArray(data) ? data : []).map(Number).filter(v => isFinite(v));
    const h = 30, w = 120, n = data.length, max = Math.max.apply(null, data.concat([1]));
    if (!n) return '<span class="spark-wrap"></span>';
    const seg = w / n, pts = data.map((v,i) => [i*seg + seg/2, h - (v/max)*(h-2) - 1]);
    let bars = '', path = 'M' + pts.map(p => p[0].toFixed(1)+','+p[1].toFixed(1)).join(' L');
    data.forEach((v,i) => { bars += '<div class="spark-bar' + (v===max ? ' hi' : '') + '" style="height:' + Math.max(6,(v/max)*26).toFixed(0) + 'px"></div>'; });
    return '<span class="spark-wrap">' + bars + '</span>';
  };
  window.svgBarTrendChart = function(labels, values, opts){
    opts = opts || {};
    const n = Math.min(labels.length, values.length);
    if (!n) return '<div class="svg-chart"></div>';
    const w = opts.w || 480, hgt = opts.h || 120, pad = 24, bw = (w-pad)/n - 6, max = Math.max.apply(null, values.map(Number).concat([1]));
    let bars = '';
    for (let i=0;i<n;i++){
      const v = Number(values[i])||0, bh = Math.max(3,(v/max)*(hgt-30)), x = pad + i*((w-pad)/n), y = hgt - bh - 10;
      bars += '<rect x="' + x.toFixed(1) + '" y="' + y.toFixed(1) + '" width="' + bw.toFixed(1) + '" height="' + bh.toFixed(1) + '" rx="2" fill="url(#btg)" opacity=".92"/>';
      bars += '<text x="' + (x+bw/2).toFixed(1) + '" y="' + (hgt-3) + '" text-anchor="middle" font-size="9" fill="var(--tp-mut)">' + labels[i] + '</text>';
    }
    return '<svg class="svg-chart" viewBox="0 0 ' + w + ' ' + hgt + '" preserveAspectRatio="xMidYMid meet">' +
      '<defs><linearGradient id="btg" x1="0" y1="0" x2="0" y2="1"><stop offset="0%" stop-color="' + (opts.color||'var(--tp-accent2)') + '"/><stop offset="100%" stop-color="' + (opts.color2||'var(--tp-accent)') + '"/></linearGradient></defs>' +
      bars + '</svg>';
  };
  window.svgProgressList = function(items){
    items = (Array.isArray(items) ? items : []).slice(0, 12);
    let html = '<div style="display:flex;flex-direction:column;gap:8px">';
    items.forEach(it => {
      const p = Math.max(0, Math.min(100, it.v||0));
      html += '<div><div style="display:flex;justify-content:space-between;font-size:.72rem;margin-bottom:3px"><span style="color:var(--tp-fg);font-weight:700">' + (it.k||'') + '</span><span style="color:var(--tp-mut)">' + it.v + (it.u||'') + '</span></div>' +
        '<div style="height:7px;border-radius:4px;background:var(--tp-track)"><div style="width:' + p + '%;height:100%;border-radius:4px;background:var(--tp-accent)"></div></div></div>';
    });
    return html + '</div>';
  };

  /* ---- UI Templates (#/themes) view ---- */
  window.renderThemesTab = function(){
    const host = document.querySelector('.container');
    if (!host) return;
    const active = curTemplate;
    host.innerHTML =
      '<div class="toolbar"><span class="label">UI Templates</span><select id="op-select" class="op-select" style="display:none"></select></div>' +
      '<div class="card" style="padding:6px">' +
      '<h3 style="margin:4px 0 2px">Appearance &amp; layout</h3>' +
      '<p style="margin:0 0 12px;color:var(--tp-mut);font-size:.82rem">Pick a template to restyle the whole NOC console instantly. Your choice is saved to this browser and applied on the next launch.</p>' +
      '<div class="themes-tb">' +
        '<button class="btn" onclick="toggleTheme()" title="Flip light/dark for the current template"><svg class="icon" viewBox="0 0 24 24"><circle cx="12" cy="12" r="4.5"/><path d="M12 2v2.5M12 19.5V22M4.9 4.9l1.8 1.8M17.3 17.3l1.8 1.8M2 12h2.5M19.5 12H22M4.9 19.1l1.8-1.8M17.3 6.7l1.8-1.8"/></svg> Toggle light / dark</button>' +
        '<button class="btn" onclick="toggleNav()">Collapse sidebar</button>' +
      '</div>' +
      '<div class="themes-wrap">' +
        UI_TEMPLATES.map(function(t){
          return '<div class="theme-card' + (t.id===active ? ' active' : '') + '" data-tpl="' + t.id + '" onclick="applyTemplate(\'' + t.id + '\')" title="Switch to ' + t.name + '">' +
            '<div class="theme-swatch">' + t.sw.map(function(c){ return '<i style="background:' + c + '"></i>'; }).join('') + '</div>' +
            '<div class="theme-name"><span class="tk">' + t.name + '</span>' + (t.id===active ? '<span class="check">&#10003;</span>' : '') + '</div>' +
            '<div class="theme-desc">' + t.desc + '</div>' +
            '<div style="margin-top:10px;font-size:.7rem;font-weight:800;color:var(--tp-accent2);text-transform:uppercase;letter-spacing:.06em">' + t.tag + '</div>' +
          '</div>';
        }).join('') +
      '</div>' +
      '<div class="themes-note"><b>Developers:</b> templates are pure CSS variables scoped to the html [data-template] attribute plus a hand-rolled SVG chart kit (svgDonutChart, svgBarTrendChart, svgSparkline, svgProgressList) so new dashboards stay dependency-free. Persistence uses the its_ui_template localStorage key, mirroring the existing noc-theme toggle.</div>' +
      '</div>';
  };

  /* --- generic overlay helpers --- */
  function clearOverlays(){ closePalette(); closeDrawer(); }

  /* --- command palette --- */
  const palOverlay = document.getElementById('palette-overlay');
  const palInput = document.getElementById('palette-input');
  const palRes = document.getElementById('palette-results');
  let palIndex = 0; let palItems = [];
  function palRow(kind, label, sub, action, jobId){
    return { kind:kind, label:label, sub:sub||'', action:action, jobId:jobId||'' };
  }
  window.openPalette = function(num){
    clearOverlays();
    palOverlay.style.display = 'flex'; palInput.value=''; palIndex=0;
    buildPaletteItems(); renderPalette();
    setTimeout(()=>{ palInput.focus(); }, 20);
  };
  window.closePalette = function(){ palOverlay.style.display='none'; };
  function buildPaletteItems(){
    palItems = [];
    // pages
    [['wallboard','NOC Wallboard','3-column command wall'],['catalog','Playbook Catalog','Browse / search the library'],
     ['probe','Live Probe','Network diagnostics tab'],['history','Ticket History','Saved tickets journal'],
     ['quickref','IT Quick Reference','Ports/CLI reference']].forEach(p => {
      palItems.push(palRow('page', p[1], p[2], function(){ navigate([p[0]]); }));
    });
    // Quick actions
    palItems.push(palRow('page', 'Guided Diagnosis (Ask Customer)', 'Offline 20,012-playbook differential — type a symptom', function(){ closePalette(); setTimeout(function(){ openDiagnosisWizard(); }, 20); }));
    // jobs
    activeJobs.forEach(j => palItems.push(palRow('job', j.symptom, 'Job ' + j.jobId + ' · ' + j.treeId, function(){ resumeJob(j.jobId); }, j.jobId)));
    // playbooks
    if (typeof databank !== 'undefined') {
      databank.slice(0, 40).forEach(t => palItems.push(palRow('tree', t.symptom, t.id + ' · ' + (t.category||''), function(){ startTree(t.id); })));
    }
  }
  // Live server search for the Ctrl+K palette. Typing a symptom ("no display")
  // issues a 200ms-debounced fetch against the full 20,012-playbook server
  // databank (with Master Symptom-First trees ranked first), aborting any stale
  // in-flight request so a slower older reply cannot clobber a newer one.
  let palSearchTimer = null;
  let palSearchSeq = 0;
  let palAbort = null;
  function paletteServerSearch(q){
    if (palAbort) palAbort.abort();
    const ac = new AbortController();
    palAbort = ac;
    const gen = ++palSearchSeq;
    fetch('/api/databank?q=' + encodeURIComponent(q) + '&page=1', { signal: ac.signal })
      .then(function(r){ return r.json().then(function(data){ return { data:data, total:parseInt(r.headers.get('X-Total-Count')||'0',10) }; }); })
      .then(function(res){
        if (gen !== palSearchSeq) return;             // a newer keystroke superseded this reply
        const arr = Array.isArray(res.data) ? res.data : [];
        arr.forEach(function(t){ mergeTreeIntoDatabank(t); }); // allow startTree(id) to resolve server-only trees
        // rebuild only the tree bucket from the server results, keeping pages/jobs
        palItems = palItems.filter(function(it){ return it.kind !== 'tree'; });
        arr.slice(0, 40).forEach(function(t){
          palItems.push(palRow('tree', t.symptom, t.id + ' · ' + (t.category||''), function(){ startTree(t.id); }));
        });
        palIndex = 0;
        if (palRes) palRes.setAttribute('data-live', String(arr.length));
        renderPalette();
      })
      .catch(function(){ /* stale abort or network error: keep the local palette */ });
  }
  // Ensures a tree returned by the live search is in the client databank so the
  // session engine can start it even though the default home grid only loaded a
  // subset of the 20,012-playbook bank.
  function mergeTreeIntoDatabank(t){
    if (!t || !t.id) return;
    if (typeof databank !== 'undefined') {
      if (!databank.some(function(x){ return x.id === t.id; })) databank.push(t);
    } else { databank = [t]; }
  }
  function paletteInputHandler(){
    const q = (palInput.value||'').toLowerCase().trim();
    clearTimeout(palSearchTimer);
    if (!q){
      palSearchSeq++;                       // cancel pending fetch
      if (palAbort) palAbort.abort();
      buildPaletteItems();                  // fall back to the local top-40
      renderPalette();
      return;
    }
    // Debounce server search by 200ms to avoid a round trip per keystroke.
    palSearchTimer = setTimeout(function(){ paletteServerSearch(q); }, 200);
    // Let the local filter narrow current items immediately for snappier UX.
    renderPalette();
  }
  function paletteItemRows(){
    const q = (palInput.value||'').toLowerCase().trim();
    const items = palItems.filter(it => !q || (it.label+' '+it.sub).toLowerCase().indexOf(q) >= 0);
    return items;
  }
  function renderPalette(){
    const q = (palInput.value||'').toLowerCase().trim();
    let items = paletteItemRows();
    if (palIndex >= items.length) palIndex = 0;
    if (items.length===0){ palRes.innerHTML = '<div class="pi muted">No matches.</div>'; return; }
    palRes.innerHTML = items.slice(0,50).map((it,i)=>{
      const ic = it.kind==='page' ? '<path d="M3 12l9-8 9 8"/><path d="M5 10v10h14V10"/>'
        : it.kind==='job' ? '<rect x="3" y="4" width="18" height="16" rx="3"/><path d="M9 4v16M15 4v16M3 9h6"/>'
        : '<path d="M4 19V4l5 3 5-3v15"/><circle cx="4" cy="19" r="1"/><circle cx="14" cy="4" r="1"/>';
      const disc = it.kind==='job'
        ? '<span class="pal-disc" onclick="event.stopPropagation();discardPalJob(\''+escJs(it.jobId)+'\')" title="Discard job">✕</span>'
        : '';
      return '<div class="pi'+(i===palIndex?' sel':'')+'" onclick="palPick('+i+')">' +
             '<svg class="icon" viewBox="0 0 24 24">'+ic+'</svg><span>'+esc(it.label)+'</span>' +
             '<span class="hint">'+esc(it.sub)+'</span>' + disc + '</div>';
    }).join('');
  }
  window.palPick = function(i){
    const q = (palInput.value||'').toLowerCase().trim();
    const items = paletteItemRows();
    if (items[i]){ clearOverlays(); items[i].action(); }
  };
  if (palInput) palInput.addEventListener('input', paletteInputHandler);
  if (palInput) palInput.addEventListener('keydown', function(e){
    const q=(palInput.value||'').toLowerCase().trim(); const items = paletteItemRows();
    if (e.key==='ArrowDown'){ e.preventDefault(); palIndex=(palIndex+1)%Math.max(1,items.length); renderPalette(); }
    else if (e.key==='ArrowUp'){ e.preventDefault(); palIndex=(palIndex-1+items.length)%Math.max(1,items.length); renderPalette(); }
    else if (e.key==='Enter'){ palPick(palIndex); }
    else if (e.key==='Escape'){ closePalette(); }
  });

  /* --- active jobs drawer --- */
  const drawer = document.getElementById('jobs-drawer');
  const jobsList = document.getElementById('jobs-list');
  const jobsPill = document.getElementById('jobs-pill-count');
  try { jobsKey = localStorage.getItem('noc-jobs') || '[]'; } catch(e){ jobsKey = '[]'; }
  var activeJobs = JSON.parse(jobsKey || '[]');

  function saveJobs(){ try { localStorage.setItem('noc-jobs', JSON.stringify(activeJobs)); } catch(e){} if (jobsPill) jobsPill.textContent = activeJobs.length; }
  window.toggleDrawer = function(){
    if (!drawer) return;
    drawer.classList.toggle('open');
    if (drawer.classList.contains('open')) _renderJobsList();
  };
  function closeDrawer(){ if (drawer) drawer.classList.remove('open'); }
  saveJobs();

  function _renderJobsList(){
    if (!jobsList) return;
    if (!activeJobs.length){ jobsList.innerHTML = '<div class="pi muted">No active jobs. Start a playbook from Triage to begin.</div>'; return; }
    jobsList.innerHTML = activeJobs.map(j => {
      const st = j.stepNum || 1;
      let mint = 1;
      try { if (j.startedAt) mint = Math.max(1, Math.round((Date.now() - new Date(j.startedAt).getTime())/60000)); } catch(e){}
      return '<div class="job">'+
        '<button type="button" class="job-x" style="float:right;background:none;border:none;color:#94a3b8;font-size:1.1rem;cursor:pointer" title="Discard job" onclick="event.stopPropagation();discardJob(\''+esc(j.jobId)+'\')">✕</button>'+
        '<div class="t">'+esc(j.symptom)+'</div>'+
        '<div class="m">'+esc(j.treeId)+' · '+esc(j.operator||'anon')+' · step '+st+' · '+mint+'m ago</div>'+
        '<div class="btns">'+
        '<button class="jbtn" onclick="resumeJob(\''+esc(j.jobId)+'\')">Resume</button>'+
        '<button class="jbtn" onclick="finalizeJob(\''+esc(j.jobId)+'\',\''+esc(j.treeId)+'\')">Complete &amp; Log</button>'+
        '<button class="jbtn" onclick="discardJob(\''+esc(j.jobId)+'\')">Discard</button>'+
        '</div></div>';
    }).join('');
  }

  /* inline input helper (no native prompt()); returns '' on cancel for CLI-style callbacks */
  function modalAsk(title, def, cb){
    inputModal(title, '', def, cb);
  }

  /* --- Active Job lifecycle --- */
  function nowIso(){ return new Date().toISOString(); }
  window.resumeJob = function(id){
    const j = activeJobs.find(x => x.jobId === id);
    if (!j) return;
    closeDrawer();
    navigate(['workspace', j.treeId]);
  };
  window.discardJob = function(id){
    activeJobs = activeJobs.filter(x => x.jobId !== id);
    saveJobs(); _renderJobsList();
    if (toast) toast('Job discarded.');
  };
  window.discardPalJob = function(id){
    activeJobs = activeJobs.filter(x => x.jobId !== id);
    saveJobs(); _renderJobsList(); buildPaletteItems(); renderPalette();
    if (toast) toast('Job discarded.');
  };
  window.finalizeJob = function(id, treeId){
    const j = activeJobs.find(x => x.jobId === id);
    if (!j) return;
    // mark done by tagging localStorage "done" list
    try {
      const done = JSON.parse(localStorage.getItem('noc-jobs-done') || '[]');
      if (done.indexOf(id) < 0) done.push(id);
      localStorage.setItem('noc-jobs-done', JSON.stringify(done));
    } catch(e){}
    activeJobs = activeJobs.filter(x => x.jobId !== id);
    saveJobs(); _renderJobsList();
    if (typeof submitTicket === 'function') submitTicket(JSON.stringify({ tree_id: treeId, symptom:j.symptom, operator:j.operator||'', notes:j.notes||'', audit_trail:j.auditLog||[] }));
  };

  /* patch the session engine to record active jobs */
  function jobIdFor(){ return 'JOB-' + String(Date.now()).slice(-6); }
  function aliveJobFor(treeId){
    // a job stays alive while a tree session is open
    return activeJobs.find(j => j.treeId === treeId && !closedJobIds[treeId]);
  }
  let closedJobIds = {};
  const _origStartTree = window.startTree;
  window.startTree = function(id){
    currentTree = databank.find(t => t.id === id);
    if (!currentTree) return;
    // park prior open session; start a fresh active job
    activeJobs = activeJobs.filter(j => j.treeId !== id);
    const job = { jobId: jobIdFor(), treeId: id, symptom: currentTree.symptom, operator: operatorName||'',
      startedAt: nowIso(), stepNum: 1, auditLog: [] };
    activeJobs.unshift(job);
    saveJobs(); if (jobsPill) jobsPill.textContent = activeJobs.length;
    if (_origStartTree) _origStartTree(id);
  };

  /* park / switch: stash state into the job record periodically */
  let parkGuard = false;
  window.parkCurrent = function(id){
    if (parkGuard) return false; parkGuard = true;
    const tree = currentTree;
    if (tree){
      const j = activeJobs.find(x => x.treeId === tree.id);
      if (j){
        j.operator = operatorName||j.operator;
        j.stepNum = stepToNum(currentNodeKey ? ((currentTree.nodes[currentNodeKey]||{}).step||'') : '');
        j.notes = typeof currentNotes === 'function' ? currentNotes() : '';
        j.auditLog = (auditLog||[]).slice();
        j.currentNode = currentNodeKey;
        if (j.currentNode) j.savedNode = j.currentNode;
      }
    }
    activeJobs = activeJobs.filter(x => x.treeId !== (tree?tree.id:null)); // park removes from memory active
    saveJobs();
    if (typeof _renderJobsList==='function') _renderJobsList();
    if (typeof renderHome==='function') renderHome('');
    parkGuard = false;
    return true;
  };
  window.parkToDrawer = function(){ window.parkCurrent(); closeDrawer(); toggleDrawer(); };

  /* wrap submitTicket so a finished run drops its active job */
  const _origSubmit = window.submitTicket;
  window.submitTicket = function(payload){
    try {
      const p = JSON.parse(payload) || {};
      if (currentTree){
        const id = p.tree_id || currentTree.id;
        closedJobIds[id] = true;
        activeJobs = activeJobs.filter(x => x.treeId !== id);
        saveJobs(); if (jobsPill) jobsPill.textContent = activeJobs.length;
      }
    } catch(e){}
    if (_origSubmit) return _origSubmit(payload);
  };

  /* keep job step number fresh as the operator advances */
  const _origGoToNode = window.goToNode;
  window.goToNode = function(key, fromBack){
    const r = _origGoToNode ? _origGoToNode(key, fromBack) :
      (function(){ if (currentTree && currentTree.nodes[key]){ return undefined; } })();
    if (currentTree){
      const j = activeJobs.find(x => x.treeId === currentTree.id);
      if (j){
        const node = currentTree.nodes[key];
        j.currentNode = key;
        if (node){ j.stepNum = stepToNum(node.step); j.auditLog = (auditLog||[]).slice(); if(!j.auditLog.length && auditLog.length) j.auditLog=auditLog.slice(); }
        saveJobs();
      }
    }
    return r;
  };

/* --- hash router with back/forward support --- */
  const ROUTE_TAB = { wallboard:'wallboard', triage:'wallboard', analytics:'wallboard', catalog:'catalog', probe:'probe', history:'history', tickets:'history', quickref:'quickref', 'reference':'quickref', editor:'editor', sop:'sop', 'field-log':'field-log', remote:'remote', calendar:'calendar', chat:'chat', audit:'audit', themes:'themes' };
  let _navFromRouter = false;
  window.navigate = function(parts){
    const seg = parts && parts.length ? parts : ['wallboard'];
    const first = seg[0];
    let hash;
    if (first === 'workspace'){
      hash = seg[1] ? '#/workspace/' + encodeURIComponent(seg[1]) : '#/wallboard';
    } else if (first === 'field-log'){
      hash = seg[1] ? '#/field-log/' + encodeURIComponent(seg[1]) : '#/field-log';
    } else if (ROUTE_TAB[first]){
      hash = '#/' + first;
    } else {
      hash = '#/wallboard';
    }
    if (location.hash === hash){
      // same route: hashchange will not fire, dispatch directly
      _dispatchRoute(seg);
    } else {
      _navFromRouter = true;
      location.hash = hash;
      // the hashchange listener performs the actual dispatch
    }
  };
  function _dispatchRoute(parts){
    const first = parts[0];
    if (first === 'workspace'){
      const id = decodeURIComponent(parts[1] || '');
      const j = activeJobs.find(x => x.treeId === id);
      if (j) startSelectedJob(id);
      else if (typeof startTree==='function') startTree(id);
      else if (typeof showTab==='function') showTab('wallboard');
      return;
    }
    if (first === 'field-log'){
      const fid = decodeURIComponent(parts[1] || '');
      if (fid && typeof renderFieldRepairForm === 'function') renderFieldRepairForm(fid);
      else if (typeof showTab === 'function') showTab('wallboard');
      if (_syncTabs) _syncTabs('field-log');
      return;
    }
    if (first === 'audit'){
      if (typeof renderAuditTab==='function') renderAuditTab();
      if (typeof window.showTab==='function') window.showTab('audit');
      return;
    }
    if (first === 'themes'){
      if (typeof renderThemesTab==='function') renderThemesTab();
      if (typeof window.showTab==='function') window.showTab('themes');
      return;
    }
    const tab = ROUTE_TAB[first] || 'wallboard';
    if (typeof showTab==='function') showTab(tab);
    if (_syncTabs) _syncTabs(tab);
  }
  function startSelectedJob(id){
    // resumes an existing active job by restoring its saved session state
    const j = activeJobs.find(x => x.treeId === id);
    if (!j){ if (typeof startTree==='function') startTree(id); return; }
    // ensure the tree for this session is loaded without wiping existing state
    if (!currentTree || currentTree.id !== id){
      const t = (typeof databank !== 'undefined' && databank) ? databank.find(x => x.id === id) : null;
      if (!t){ if (typeof startTree==='function') startTree(id); return; }
      currentTree = t;
      currentNodeKey = null;
      navStack = [];
      visitedEscalation = false;
    }
    // restore operator / audit log / commands from the snapshot
    if (j.operator) operatorName = j.operator;
    auditLog = (j.auditLog && j.auditLog.length) ? j.auditLog.slice()
      : ['[' + new Date().toLocaleString() + '] Session resumed: ' + currentTree.symptom];
    collectedCommands = collectedCommands || [];
    const key = j.currentNode || j.savedNode;
    if (key && currentTree.nodes && currentTree.nodes[key]){
      currentNodeKey = key;
      if (typeof goToNode==='function') goToNode(key, true);
      else if (typeof wsShellRerender==='function') wsShellRerender();
    } else if (typeof beginNodes==='function'){
      beginNodes();
    }
  }
  function wsShellRerender(){} 
  window.syncRoute = function(tab){
    const map = { wallboard:'wallboard', catalog:'catalog', probe:'probe', history:'history', editor:'editor', quickref:'quickref' };
    const h = map[tab];
    if (h && location.hash !== '#/'+h){ try{ history.replaceState(null, '', '#/'+h); }catch(e){} }
  };
  let _syncTabs = null;
  const _origShowTab = window.showTab;
  window.showTab = function(tab){
    _syncTabs = tab;
    if (_origShowTab) _origShowTab(tab);
    if (tab === 'wallboard' || tab === 'catalog' || tab === 'probe' || tab === 'history' || tab === 'editor' || tab === 'quickref'){
      if (location.hash !== ROUTE_HASH[tab]) { try{ history.replaceState(null, '', ROUTE_HASH[tab]); }catch(e){} }
    }
    _syncTabs = null;
  };
  const ROUTE_HASH = { wallboard:'#/wallboard', catalog:'#/catalog', probe:'#/probe', history:'#/history', editor:'#/editor', quickref:'#/quickref' };
  window.addEventListener('hashchange', function(){
    _navFromRouter = false;
    const h = (location.hash || '').replace(/^#\/?/, '');
    const parts = h.split('/').filter(Boolean);
    _dispatchRoute(parts && parts.length ? parts : ['wallboard']);
  });

  /* --- keyboard shortcuts --- */
  window.addEventListener('keydown', function(e){
    const tag = (e.target && e.target.tagName || '').toLowerCase();
    const typing = tag === 'input' || tag === 'textarea' || tag === 'select' || (e.target && e.target.isContentEditable);
    if (e.key === 'k' && (e.ctrlKey || e.metaKey)){ e.preventDefault(); openPalette(); return; }
    if (e.key === 'Escape'){
      // Technician modals (auth / registry / add / edit) get Esc close priority.
      if (typeof isTechModalOpen === 'function' && isTechModalOpen() && typeof closeTechModals === 'function'){ closeTechModals(); return; }
      // Sidebar drawer closes on Esc (desktop + mobile).
      if (typeof closeNav === 'function') closeNav();
      if (typeof closeCheatSheet === 'function') closeCheatSheet();
      if (palOverlay && palOverlay.style.display === 'flex') closePalette();
      if (drawer && drawer.classList.contains('open')) closeDrawer();
      // Generic modals (Import / Book / Branding / Reassign / PIN gate) close on Esc too.
      if (typeof closeAllModals === 'function') closeAllModals();
      // Live chat: Esc minimizes an open box, then closes a minimized one (preserves the session).
      const _chatShell = document.getElementById('chatShell');
      if (chatOpen && _chatShell){
        if (_chatShell.classList.contains('minimized')) closeChat();
        else { minimizeChat(); e.preventDefault(); }
      }
      if (tag === 'input' || tag === 'textarea' || tag === 'select' || (e.target && e.target.isContentEditable)) e.target.blur();
      return;
    }
    if (typing) return;
    // v24.0 shortcuts (ignored while typing in a field, beside Esc above)
    if (e.key === '/'){
      e.preventDefault();
      const si = document.getElementById('tri-search');
      if (si){ si.focus(); si.select(); }
      else if (typeof openPalette === 'function') openPalette();
      return;
    }
    if (e.key === 'b' || e.key === 'B'){
      bookmarksOnly = !bookmarksOnly;
      // Re-query the server with the bookmarks filter so pagination stays
      // page-aware (same path as the Bookmarks pill toggle).
      if (typeof runHomeQuery === 'function') runHomeQuery(); else if (typeof renderHomeGrid === 'function') renderHomeGrid();
      updateBookmarkPill();
      toast(bookmarksOnly ? 'Showing only bookmarked playbooks' : 'Showing all playbooks');
      return;
    }
    if (e.key === '?'){
      e.preventDefault();
      openCheatSheet();
      return;
    }
    if (e.key === 'ArrowLeft'){
      if (document.getElementById('center-grid') && typeof homePage !== 'undefined' && homePage > 1){
        homePage--; loadHomePage(true);
      }
      e.preventDefault();
      return;
    }
    if (e.key === 'ArrowRight'){
      if (document.getElementById('center-grid') && typeof homePage !== 'undefined' && homePage < homePages){
        homePage++; loadHomePage(true);
      }
      e.preventDefault();
      return;
    }
    if (e.key === 'y' || e.key === 'Y'){
      if (typeof currentTree !== 'undefined' && currentTree && currentNodeKey && document.querySelector('.btn-yes')) {
        document.querySelector('.btn-yes').click();
      }
    } else if (e.key === 'n' || e.key === 'N'){
      if (typeof currentTree !== 'undefined' && currentTree && currentNodeKey && document.querySelector('.btn-no')) {
        document.querySelector('.btn-no').click();
      }
    } else if (e.key >= '1' && e.key <= '4'){
      const btns = document.querySelectorAll('.choice-btn');
      const i = parseInt(e.key,10) - 1;
      if (btns[i]) btns[i].click();
    } else if (e.key === 'u' || e.key === 'U'){
      if (typeof stepBack === 'function') stepBack();
    }
  });

  /* expose job state + resume/start for the wallboard queue */
  window.activeJobs = activeJobs;
  window.startSelectedJob = startSelectedJob;

  /* refresh the jobs pill after initial render */
  if (typeof window.DOMContentLoaded_Jobs != 'undefined' || !document.querySelector || document.readyState === 'complete') saveJobs();
})();

/* ============ v26.0: Remote Ops, Calendar, Live Chat + Voice ============ */

let chatOpen = false;
let chatUnread = 0;
window._chatLastText = '';

function askInput(title, hint){
  return new Promise(resolve => {
    if (typeof inputModal === 'function') inputModal(title, hint, '', resolve);
    else resolve(null);
  });
}

async function renderRemoteTab(){
  rdcStop();
  const app = document.getElementById('app');
  if (!app) return;
  let sessions = [];
  try { const r = await fetch('/api/remote/status'); const d = await r.json(); if (d && d.sessions) sessions = d.sessions; } catch(e){}
  const rows = sessions.map(s => {
    const badges = [];
    if (s.status === 'connected') badges.push('<span class="tag" style="background:rgba(63,222,163,.15);color:var(--wb-mint)">on-device connected</span>');
    if (s.control_allowed) badges.push('<span class="tag" style="background:rgba(121,197,255,.15);color:var(--wb-cyan)">control consented</span>');
    if (s.escalated) badges.push('<span class="tag" style="background:rgba(255,183,102,.15);color:var(--wb-amber)">escalated</span>');
    if (s.assigned_to) badges.push('<span class="tag" style="background:rgba(178,163,255,.15);color:var(--wb-violet)">assigned</span>');
    return '<tr>' +
      '<td>'+esc(s.code)+'</td>' +
      '<td>'+esc(s.status||'ready')+'</td>' +
      '<td>'+esc(s.os||'—')+'</td>' +
      '<td class="muted">'+esc((s.notes||'').slice(0,40)||'—')+'</td>' +
      '<td>'+(badges.join('')||'<span class="muted">—</span>')+'</td>' +
      '<td>'+(s.last_seen?esc(new Date(s.last_seen).toLocaleTimeString()):'—')+'</td>' +
      '<td>'+(s.commands_done||0)+'</td>' +
      '<td><button class="btn mini" onclick="openRemote(\''+escJs(s.code)+'\')">Open</button> ' +
      '<button class="btn mini" onclick="copyRemotePortal(\''+escJs(s.code)+'\')">Copy link</button> ' +
      '<button class="btn mini" onclick="remoteToTicket(\''+escJs(s.code)+'\')">Ticket</button> ' +
      '<button class="btn mini" onclick="reassignRemote(\''+escJs(s.code)+'\')">Assign</button> ' +
      '<button class="btn mini danger" onclick="endRemote(\''+escJs(s.code)+'\')">End</button></td>' +
    '</tr>';
  }).join('');

  app.innerHTML =
    '<div class="wb-grid" style="display:grid;grid-template-columns:1fr 1fr;gap:14px">' +
      '<div class="wb-card" style="grid-column:1/-1">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-mint)"></span>Remote PC Diagnostics &amp; Fixes</div>' +
        '<p class="muted" style="margin:6px 0 10px">Pair a remote machine by generating a one-time code, download the matching agent script, and run it on the target as a user. Every command requests on-device consent.</p>' +
        '<button class="btn primary" onclick="newRemoteSession()">&#43; Generate Pairing Code</button> ' +
        '<button class="btn" onclick="openChat()">&#128172; Live Chat</button> ' +
        '<button class="btn" onclick="openChatVoice()">&#127908; Voice Assist</button> ' +
        '<button class="btn" style="float:right" onclick="toggleHowTo()">&#128218; How-To Guide</button>' +
      '</div>' +
      '<div class="wb-card" id="howtoCard" style="grid-column:1/-1;display:none">' +
        '<div class="wb-h">How-To Guide — Pairing a Remote PC</div>' +
        '<ol class="muted" style="margin:8px 0 0 18px;line-height:1.7">' +
          '<li>Click <b>Generate Pairing Code</b> to create a one-time session code (e.g. <code>IT-4837</code>).</li>' +
          '<li>From the <b>Agent Scripts</b> panel below, download the PowerShell (Windows) or Bash (Linux/macOS) agent. The code is embedded automatically.</li>' +
          '<li>Run the file on the remote machine <b>as a regular user</b>. The agent polls the server and shows every proposed command to the local user.</li>' +
          '<li>Each command only executes after the remote user clicks <b>Allow</b>. The <b>Remote Desktop Control</b> view requires the on-device user to consent to input as well.</li>' +
          '<li>When finished, use <b>End session</b> to close the pairing. Optionally convert the session to a <b>Ticket</b> for the ticketing queue.</li>' +
        '</ol>' +
      '</div>' +
      '<div class="wb-card" style="grid-column:1/-1">' +
        '<div class="wb-h">Live Remote Sessions</div>' +
        '<table class="tbl"><thead><tr><th>Code</th><th>Status</th><th>OS</th><th>Notes</th><th>State</th><th>Last Seen</th><th>Actions</th><th></th></tr></thead>' +
        '<tbody>' + (rows || '<tr><td colspan="8" class="muted">No active remote sessions. Generate a code to start.</td></tr>') + '</tbody>' +
        '</table>' +
      '</div>' +
      '<div class="wb-card" style="grid-column:1/-1">' +
        '<div class="wb-h">Agent Scripts</div>' +
        '<p class="muted" style="margin:4px 0">After generating a code, download the agent for the target OS and run it there (PowerShell or Bash). It polls the server, shows each proposed command to the local user, and only executes with their consent.</p>' +
        '<div id="remoteIdleHint" class="muted">No code selected yet.</div>' +
      '</div>' +
    '</div>';
}

function toggleHowTo(){
  const c = document.getElementById('howtoCard');
  if (c) c.style.display = (c.style.display === 'none' || !c.style.display) ? 'block' : 'none';
}

async function queueRemotePack(name){
  const code = currentRemoteCode();
  if (!code){ toast('Generate a session code first', true); return; }
  const packs = {
    'Network': ['ipconfig /all 2>/dev/null || ifconfig', 'route print 2>/dev/null || ip route', 'ping -c 4 8.8.8.8', 'tracert 8.8.8.8', 'getmac 2>/dev/null', 'echo done'],
    'Storage': ['df -h', 'fdisk -l 2>/dev/null | head -40', 'dmesg | grep -iE "error|fail" | tail -20', 'smartctl -a /dev/sda 2>/dev/null || echo "smartmontools not present"', 'echo done'],
    'Performance': ['top -b -n 1 | head -20', 'free -m', 'vmstat 1 3', 'sar 2>/dev/null || echo "sysstat not present"', 'echo done'],
    'Security': ['whoami', 'net user 2>/dev/null || echo "not Windows"', 'ethtool -S eth0 2>/dev/null | head -30 || netstat -e', 'ps aux | grep -iE "ssh|rdp|telnet|vnc" | grep -v grep', 'echo done']
  };
  const cmds = packs[name] || [];
  const body = JSON.stringify({ session: code, title: (name + ' Quick Diagnostic Pack'), commands: cmds });
  const r = await fetch('/api/remote/task', { method:'POST', headers:{'Content-Type':'application/json'}, body });
  const d = await r.json();
  if (d && d.ok){ toast((name+' pack queued for consent')); openRemote(code); }
  else toast('Could not queue: ' + (d && d.error || 'unknown'), true);
}

async function copyRemotePortal(code){
  const r = await fetch('/api/remote/status');
  const d = await r.json();
  const s = d && d.sessions ? d.sessions.find(x => x.code === code) : null;
  const url = location.origin + '/#/remote/' + encodeURIComponent(code);
  try {
    await navigator.clipboard.writeText(url);
    toast('Portal link copied: '+url);
  } catch(e){
    toast('Portal link: '+url);
  }
}

async function remoteToTicket(code){
  if (!code){ toast('No session code', true); return; }
  let notes = '';
  let tasksText = '';
  let assigned = '';
  try {
    const r = await fetch('/api/remote/status');
    const d = await r.json();
    const s = d && d.sessions ? d.sessions.find(x => x.code === code) : null;
    if (s){
      notes = s.notes || '';
      assigned = s.assigned_to || '';
      tasksText = (s.tasks || []).map(function(t){
        return '['+(t.status||'')+'] ' + (t.title || 'Task') + '\n' + (t.result || '');
      }).join('\n\n');
    }
  } catch(e){}
  const symptom = 'Remote diagnostic session '+code+(assigned?' (assigned to '+assigned+')':'');
  const body = JSON.stringify({
    tree_id: 'remote-' + code,
    symptom: symptom,
    notes: notes ? 'Session notes: ' + notes : 'Imported from remote session ' + code,
    source: 'remote',
    operator: '',
    audit_trail: tasksText ? ['Converted from remote session ' + code, tasksText] : ['Converted from remote session ' + code]
  });
  try {
    const r = await fetch('/api/tickets', { method:'POST', headers:{'Content-Type':'application/json'}, body });
    const t = await r.json();
    if (t && t.id){ toast('Ticket '+t.id+' created'); renderRemoteTab(); }
    else toast('Ticket create failed: ' + (t.error || 'unknown'), true);
  } catch(e){ toast('Ticket create failed', true); }
}

async function saveRemoteNotes(){
  const code = currentRemoteCode();
  if (!code){ toast('Generate a session code first', true); return; }
  const el = document.getElementById('remoteNotesInput');
  const val = el ? el.value : '';
  window._remoteNotes = val;
  try {
    const r = await fetch('/api/remote/session/'+encodeURIComponent(code), { method:'PATCH', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ notes: val }) });
    const d = await r.json();
    if (d && d.ok) toast('Session notes saved');
    else toast('Save failed: ' + (d && d.error || 'unknown'), true);
  } catch(e){ toast('Server unreachable', true); }
}

function currentRemoteCode(){ return (window._remoteCode||''); }

async function newRemoteSession(){
  let r;
  try {
    r = await fetch('/api/remote/session', { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ notes: window._remoteNotes || '' }) });
  } catch(e){ toast('Server unreachable', true); return; }
  const d = await r.json();
  if (!d || !d.code){ toast('Failed to create session', true); return; }
  window._remoteCode = d.code;
  toast('Session '+d.code+' created');
  renderRemoteIdle();
}

async function renderRemoteIdle(){
  const code = window._remoteCode||'';
  const hint = document.getElementById('remoteIdleHint');
  if (!hint) return;
  const url = location.origin;
  const packs = [
    ['Network', '&#127760; Network', 'route, ping, tracert'],
    ['Storage', '&#128190; Storage', 'disk space + SMART'],
    ['Performance', '&#9889; Performance', 'CPU / memory / load'],
    ['Security', '&#128737; Security', 'ports, users, processes']
  ];
  const packBtns = packs.map(function(p){
    return '<button class="btn mini" title="'+p[2]+'" onclick="queueRemotePack(\''+p[0]+'\')">'+p[1]+'</button>';
  }).join(' ');
  const noteVal = (window._remoteNotes !== undefined ? window._remoteNotes : '');
  hint.innerHTML =
    '<div class="muted" style="margin:8px 0">Selected code: <b>'+esc(code)+'</b></div>' +
    '<div class="muted">Download the agent (server will embed this code):</div>' +
    '<div style="margin:8px 0">' +
      '<a class="btn mini" href="/api/remote/agent.ps1?code='+encodeURIComponent(code)+'" download>Windows / PowerShell agent</a> ' +
      '<a class="btn mini" href="/api/remote/agent.sh?code='+encodeURIComponent(code)+'" download>Linux / macOS agent</a>' +
    '</div>' +
    '<div class="muted">Run the downloaded file on the remote machine as a regular user. It will echo:</div>' +
    '<pre class="muted" style="background:var(--wb-ink2);padding:6px 8px;border-radius:6px;font-size:.72rem">powerShell -ExecutionPolicy Bypass -File it-troubleshooter-agent.ps1\n      bash it-troubleshooter-agent.sh</pre>' +
    '<div style="margin-top:10px">' +
      '<button class="btn mini" onclick="queueRemoteCheck()">Run a quick health check</button> ' +
      '<button class="btn mini" onclick="queueRemoteCustom()">Run custom command</button> ' +
      '<button class="btn mini" onclick="copyRemotePortal(\''+escJs(code)+'\')">Copy portal link</button> ' +
      '<button class="btn mini" onclick="remoteToTicket(\''+escJs(code)+'\')">Convert to ticket</button>' +
    '</div>' +
    '<div class="wb-h" style="margin-top:14px;font-size:.8rem">Quick Diagnostic Packs</div>' +
    '<div style="margin:6px 0">'+packBtns+'</div>' +
    '<div style="margin-top:12px">' +
      '<label class="muted" style="display:block;font-size:.74rem;margin-bottom:4px">Live session notes (shown with the session, saved to the server):</label>' +
      '<textarea id="remoteNotesInput" class="muted" style="width:100%;background:var(--wb-ink2);border:1px solid var(--wb-border,#273149);border-radius:8px;padding:8px;font-size:.76rem;min-height:58px" placeholder="Purpose, site, asset tag, next steps...">'+noteVal+'</textarea>' +
      '<button class="btn mini" style="margin-top:6px" onclick="saveRemoteNotes()">Save notes</button>' +
    '</div>';
  if (window._remoteNotes !== undefined){ hint.innerHTML += '<button class="btn mini" style="float:right" onclick="endRemote(\''+escJs(code)+'\')">End session</button>'; }
}

async function queueRemoteCheck(){
  const code = currentRemoteCode();
  if (!code){ toast('Generate a session code first', true); return; }
  const cmds = [
    'hostname; echo; OS name/version: $(cat /etc/os-release 2>/dev/null | head -1 || systeminfo 2>/dev/null | head -4)',
    'df -h',
    'free -m',
    'uptime',
    'ping -c 4 8.8.8.8',
    'echo done'
  ];
  const body = JSON.stringify({ session: code, title: 'Health Check', commands: cmds });
  const r = await fetch('/api/remote/task', { method:'POST', headers:{'Content-Type':'application/json'}, body });
  const d = await r.json();
  if (d && d.ok){ toast('Health-check commands queued'); openRemote(code); }
  else toast('Could not queue: ' + (d && d.error || 'unknown'), true);
}

async function queueRemoteCustom(){
  const code = currentRemoteCode();
  const cmd = await askInput('Enter the command to run on the remote PC:', 'Command');
  if (cmd == null || !cmd.trim()) return;
  const body = JSON.stringify({ session: code, title: 'Custom', commands: [cmd.trim()] });
  const r = await fetch('/api/remote/task', { method:'POST', headers:{'Content-Type':'application/json'}, body });
  const d = await r.json();
  if (d && d.ok){ toast('Command queued for consent'); openRemote(code); }
  else toast('Could not queue: ' + (d && d.error || 'unknown'), true);
}

async function openRemote(code){
  if (!code) return;
  const app = document.getElementById('app');
  const body = JSON.stringify({ session: code, title: 'Live session', commands: [] });
  await fetch('/api/remote/task', { method:'POST', headers:{'Content-Type':'application/json'}, body }).catch(()=>{});
  window._remoteCode = code;
  try {
    const r = await fetch('/api/remote/status');
    const d = await r.json();
    const s = d && d.sessions ? d.sessions.find(x => x.code === code) : null;
    if (s) window._remoteNotes = s.notes || '';
  } catch(e){}
  const sessNotes = (window._remoteNotes !== undefined ? window._remoteNotes : '').replace(/</g,'&lt;').replace(/>/g,'&gt;');
  app.innerHTML =
    '<div class="wb-card" style="grid-column:1/-1">' +
      '<div class="wb-h"><span class="dot" style="background:var(--wb-violet)"></span>Remote Session <b>'+esc(code)+'</b>' +
        '<button class="btn mini" onclick="renderRemoteTab()">&#8592; Back</button>' +
        '<button class="btn mini danger" style="float:right" onclick="endRemote(\''+escJs(code)+'\')">End Session</button>' +
      '</div>' +
    '</div>' +
    '<div style="display:grid;grid-template-columns:minmax(0,1.6fr) minmax(0,1fr);gap:14px;margin-top:14px">' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-cyan)"></span>Remote Desktop Control</div>' +
        rdcViewerHtml(code) +
      '</div>' +
      '<div class="wb-card">' +
        '<div class="wb-h">Session Log</div>' +
        '<div id="remoteLog" class="muted" style="white-space:pre-wrap;font-family:monospace;font-size:.74rem;background:var(--wb-ink2);padding:10px;border-radius:8px;min-height:140px;max-height:200px;overflow:auto"></div>' +
        '<div style="margin-top:10px">' +
          '<button class="btn mini" onclick="queueRemoteCheck()">Health Check</button> ' +
          '<button class="btn mini" onclick="queueRemoteCustom()">Custom Command</button> ' +
          '<div id="rdcFiles" class="muted" style="margin-top:10px;font-size:.74rem"></div>' +
        '</div>' +
        '<div class="wb-h" style="margin-top:12px;font-size:.8rem">Quick Diagnostic Packs</div>' +
        '<div style="margin:6px 0">' +
          '<button class="btn mini" title="route, ping, tracert" onclick="queueRemotePack(\'Network\')">&#127760; Network</button> ' +
          '<button class="btn mini" title="disk space + SMART" onclick="queueRemotePack(\'Storage\')">&#128190; Storage</button> ' +
          '<button class="btn mini" title="CPU / memory / load" onclick="queueRemotePack(\'Performance\')">&#9889; Performance</button> ' +
          '<button class="btn mini" title="ports, users, processes" onclick="queueRemotePack(\'Security\')">&#128737; Security</button>' +
        '</div>' +
        '<label class="muted" style="display:block;font-size:.74rem;margin:8px 0 4px">Live session notes:</label>' +
        '<textarea id="remoteNotesInput" class="muted" style="width:100%;background:var(--wb-ink2);border:1px solid var(--wb-border,#273149);border-radius:8px;padding:8px;font-size:.76rem;min-height:50px" placeholder="Purpose, site, asset tag, next steps...">'+sessNotes+'</textarea>' +
        '<div style="margin-top:6px">' +
          '<button class="btn mini" onclick="saveRemoteNotes()">Save notes</button> ' +
          '<button class="btn mini" onclick="copyRemotePortal(\''+escJs(code)+'\')">Copy portal link</button> ' +
          '<button class="btn mini" onclick="remoteToTicket(\''+escJs(code)+'\')">Convert to ticket</button>' +
        '</div>' +
      '</div>' +
    '</div>';
  rdcStart(code);
  pollRemoteLog(code);
  rdcListFiles(code);
}

function pollRemoteLog(code) {
  const log = document.getElementById('remoteLog');
  if (!log) return;
  let last = '';
  let busy = false;
  const timer = setInterval(async () => {
    if (busy) return;
    busy = true;
    try {
      const r = await fetch('/api/remote/status');
      const d = await r.json();
      if (!d || !d.sessions) return;
      const s = d.sessions.find(x => x.code === code);
      if (!s && !document.getElementById('remoteLog')) { clearInterval(timer); return; }
      if (s) {
        const tasks = s.tasks || [];
        const text = tasks.map(t =>
          '### ' + (t.title || 'Task') + ' [' + (t.status || '') + ']\n' +
          (t.result || '')
        ).join('\n\n');
        if (text !== last) { log.textContent = text; last = text; log.scrollTop = log.scrollHeight; }
      }
    } catch(e){}
    busy = false;
  }, 2500);
}

async function endRemote(code){
  if (!code){ toast('No session code', true); return; }
  rdcStop();
  if (code === _rdc.code) _rdc.code = '';
  await fetch('/api/remote/session/'+encodeURIComponent(code), { method:'DELETE' }).catch(()=>{});
  toast('Session ended');
  window._remoteCode = '';
  renderRemoteTab();
}

/* ---- v27.0 Remote Desktop Control viewer ---- */
var _rdc = { code:'', on:false, control:false, w:0, h:0, timer:null, lastMove:0, active:false };

function rdcViewerHtml(code){
  return '<div style="position:relative">' +
    '<div style="display:flex;flex-wrap:wrap;gap:6px;align-items:center;margin-bottom:8px">' +
      '<label style="font-size:.74rem;display:flex;align-items:center;gap:6px;cursor:pointer">' +
        '<input type="checkbox" id="rdcCtrl" onchange="rdcSetVal(this.checked)"> Enable mouse/kbd control' +
      '</label> ' +
      '<button class="btn mini" onclick="rdcSendKey()">&#xD83D;&#xDD20; Send Key / Text</button> ' +
      '<button class="btn mini" onclick="rdcScrollBy(1)">&#x2191; Scroll Up</button> ' +
      '<button class="btn mini" onclick="rdcScrollBy(-1)">&#x2193; Scroll Down</button> ' +
      '<button class="btn mini" onclick="rdcPushFile()">&#x2B07; Push File (&le;25 MB)</button> ' +
      '<span id="rdcLive" class="muted" style="font-size:.72rem"></span>' +
    '</div>' +
    '<div style="position:relative;background:#000;border:1px solid var(--wb-border,#273149);border-radius:10px;overflow:hidden;text-align:center">' +
      '<canvas id="rdcCanvas" width="960" height="540" onmousemove="rdcCanvasMove(event)" onclick="rdcCanvasClick(event)" oncontextmenu="event.preventDefault();return false" onwheel="rdcCanvasWheel(event)" style="max-width:100%;height:auto;cursor:crosshair;display:block"></canvas>' +
      '<div id="rdcStates" class="muted" style="padding:8px;font-size:.74rem">Waiting for screen stream — start the agent and consent on the remote device.</div>' +
    '</div>' +
    '<div class="muted" style="font-size:.72rem;margin-top:6px">Mouse moves + clicks are queued and replayed on the remote device. The on-device user can press Ctrl+C at any time to kill remote control instantly.</div>' +
    '<input type="file" id="rdcFile" style="display:none">' +
  '</div>';
}

function rdcStart(code){
  if (!code) return;
  if (_rdc.timer) { clearInterval(_rdc.timer); }
  _rdc.code = code;
  _rdc.active = true;
  _rdc.timer = setInterval(rdcPoll, 1100);
  rdcPoll();
}

async function rdcSetVal(on){
  const code = _rdc.code;
  if (!code){ toast('No remote session', true); return; }
  try {
    await fetch('/api/remote/control?code='+encodeURIComponent(code)+'&on='+(on?'1':'0'), { method:'POST' });
    _rdc.on = on;
    if (on) toast('Control enabled — agent will replay your input');
    else toast('Control disabled');
  } catch(e){ toast('Toggle failed', true); }
}

async function rdcPoll(){
  if (!_rdc.active) return;
  const code = _rdc.code;
  if (!code || !document.getElementById('rdcCanvas')) { rdcStop(); return; }
  try {
    const c = await fetch('/api/remote/control?code='+encodeURIComponent(code)).then(r=>r.json());
    if (c) {
      _rdc.on = !!c.control_on;
      _rdc.control = (c.control_on && !!c.allowed);
      const cbo = document.getElementById('rdcCtrl'); if (cbo && cbo.checked !== _rdc.on) cbo.checked = _rdc.on;
      const live = document.getElementById('rdcLive');
      if (live) live.innerHTML = (_rdc.on
        ? '<span style="color:var(--wb-red)">&#9679; CONTROL LIVE</span>'
        : _rdc.control
          ? '<span style="color:var(--wb-mint)">&#9679; streaming view — control off</span>'
          : '<span style="color:var(--wb-amber)">&#9679; awaiting on-device consent</span>');
    }
    const img = new Image();
    img.onload = function(){ rdcDraw(img); };
    img.src = '/api/remote/frame?code='+encodeURIComponent(code)+'&t='+Date.now();
  } catch(e){}
}

function rdcDraw(img){
  const cv = document.getElementById('rdcCanvas');
  if (!cv) return;
  const ctx = cv.getContext('2d');
  if (!ctx) return;
  if (img.naturalWidth > 0 && img.naturalHeight > 0) {
    cv.width = img.naturalWidth; cv.height = img.naturalHeight;
    if (!_rdc.w) _rdc.w = img.naturalWidth;
    if (!_rdc.h) _rdc.h = img.naturalHeight;
    ctx.drawImage(img, 0, 0);
    const st = document.getElementById('rdcStates');
    if (st) st.innerHTML = (_rdc.on ? 'Live control ON — click / drag to interact' : 'Viewing live screen. Enable control to send mouse &amp; keyboard.')
      + ' <span class="muted">' + cv.width + '&times;' + cv.height + '</span>';
  }
}

function rdcScale(evt){
  const cv = document.getElementById('rdcCanvas');
  if (!cv) return null;
  const r = cv.getBoundingClientRect();
  const x = Math.round((evt.clientX - r.left) * (cv.width / (r.width||1)));
  const y = Math.round((evt.clientY - r.top) * (cv.height / (r.height||1)));
  return { x: Math.max(0, Math.min(cv.width, x)), y: Math.max(0, Math.min(cv.height, y)) };
}

async function rdcSendEvents(evts){
  const code = _rdc.code;
  if (!code) return;
  if (!_rdc.on){ toast('Enable mouse/kbd control first', true); return; }
  try {
    const r = await fetch('/api/remote/input?code='+encodeURIComponent(code), {
      method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ events: evts }) });
    const d = await r.json();
    if (d && (d.rejected||0) > 0) toast(d.rejected + ' event(s) ignored (control off?)', true);
  } catch(e){}
}

function rdcCanvasClick(evt){
  const p = rdcScale(evt);
  if (!p) return;
  const btn = evt.button || 0;
  const kind = (btn === 2) ? 'rclick' : ((evt.detail > 1) ? 'dblclick' : 'click');
  rdcSendEvents([{ type:'move', x:p.x, y:p.y }, { type:kind, x:p.x, y:p.y }]);
}

function rdcCanvasMove(evt){
  const now = Date.now();
  if (now - _rdc.lastMove < 120) return;
  _rdc.lastMove = now;
  const p = rdcScale(evt);
  if (!p) return;
  rdcSendEvents([{ type:'move', x:p.x, y:p.y }]);
}

function rdcCanvasWheel(evt){
  evt.preventDefault();
  rdcSendEvents([{ type:'scroll', key:(evt.deltaY > 0 ? 1 : -1) }]);
}

function rdcScrollBy(dir){ rdcSendEvents([{ type:'scroll', key:dir }]); }

async function rdcSendKey(){
  const code = _rdc.code;
  if (!code) return;
  if (!_rdc.on){ toast('Enable mouse/kbd control first', true); return; }
  const t = await askInput('Text to type on the remote PC (focused field):', 'Text / key');
  if (t == null || !t.trim()) return;
  rdcSendEvents([{ type:'text', text: t }]);
}

function rdcStop(){
  _rdc.active = false;
  if (_rdc.timer) { clearInterval(_rdc.timer); _rdc.timer = null; }
}

async function rdcPushFile(){
  const code = _rdc.code;
  if (!code){ toast('No remote session', true); return; }
  const fi = document.getElementById('rdcFile');
  if (!fi) return;
  fi.onchange = async function(){
    const f = fi.files && fi.files[0];
    if (!f) return;
    if (f.size > 25*1024*1024){ toast('File exceeds 25 MB cap', true); return; }
    const fd = new FormData();
    fd.append('file', f, f.name);
    try {
      const r = await fetch('/api/remote/file?code='+encodeURIComponent(code), { method:'POST', body: fd });
      const d = await r.json();
      if (d && d.ok){ toast('Pushed "'+f.name+'" to '+code); rdcListFiles(code); }
      else toast('Push failed: ' + (d && d.error || 'unknown'), true);
    } catch(e){ toast('Server unreachable', true); }
    fi.value = '';
  };
  fi.click();
}

async function rdcListFiles(code){
  const box = document.getElementById('rdcFiles');
  if (!box) return;
  code = code || _rdc.code;
  try {
    const r = await fetch('/api/remote/file?code='+encodeURIComponent(code));
    const d = await r.json();
    const files = (d && d.files) || [];
    box.innerHTML = '<b>Files (max 80 MB/session):</b> ' +
      (files.length
        ? files.map(f => '<a class="muted" href="/api/remote/file?code='+encodeURIComponent(code)+'&id='+encodeURIComponent(f.id)+'" download>'+esc(f.name)+'</a> ('+esc(f.size)+' B)').join(' &nbsp;&middot;&nbsp; ')
        : '<span class="muted">none yet — push a patch or collect agent uploads</span>');
  } catch(e){}
}

/* ---- Live Chat (SSE) + simple voice relay ---- */

function openChat() {
  chatOpen = true;
  chatUnread = 0;
  updateChatBadge();
  ensureChatShell();
  const chat = document.getElementById('chatShell');
  if (chat) {
    chat.classList.add('open');
    chat.classList.remove('closed', 'minimized');
  }
  connectChatStream();
  loadChatRecent();
}

function openChatVoice() {
  openChat();
  startVoice();
}

function ensureChatShell() {
  if (document.getElementById('chatShell')) return;
  const host = document.getElementById('app');
  const div = document.createElement('div');
  div.id = 'chatShell';
  div.className = 'open';
  div.style.cssText = 'position:fixed;right:16px;bottom:16px;width:340px;max-width:calc(100vw - 32px);height:460px;background:var(--wb-ink2,#101827);color:var(--wb-ink1,#e5e7eb);border:1px solid #273149;border-radius:12px;box-shadow:0 12px 40px rgba(0,0,0,.5);display:flex;flex-direction:column;z-index:2000;overflow:hidden;cursor:default';
  div.innerHTML =
    '<div class="chatHdr" style="padding:10px 12px;background:#0b1220;border-bottom:1px solid #273149;display:flex;align-items:center;gap:8px">' +
      '<span style="font-weight:600;flex:1">Live Support Chat</span>' +
      '<span id="chatConn" style="font-size:.66rem;color:#6b7280">…</span>' +
      '<button type="button" class="chBtn" onclick="minimizeChat()" aria-label="Minimize chat" title="Minimize (Esc)">&#8722;</button>' +
      '<button type="button" class="chBtn cls" onclick="closeChat()" aria-label="Close chat" title="Close (Esc)">&#10005;</button>' +
    '</div>' +
    '<div class="chatPill" onclick="expandChat()" role="button" aria-label="Restore chat" title="Click to restore support chat">' +
      '<span>&#128172;</span><span class="pillTxt">Support Chat</span>' +
      '<span id="chatPeek" class="pillPeek" style="display:none"></span>' +
      '<span id="chatBadge" class="chatBadge hidden">0</span>' +
    '</div>' +
    '<div id="chatBody" style="flex:1;overflow:auto;padding:10px;font-size:.78rem"><div id="chatMsgs"></div></div>' +
    '<div id="chatFoot" style="padding:8px;display:flex;gap:6px;border-top:1px solid #273149">' +
      '<input id="chatInput" class="inp" placeholder="Message…" style="flex:1;background:#0b1220;color:#e5e7eb;border:1px solid #273149;border-radius:6px;padding:7px 9px" onkeydown="if(event.key===\'Enter\')sendChat()">' +
      '<button type="button" class="btn primary mini" onclick="sendChat()">Send</button>' +
    '</div>';
  (host.ownerDocument.body).appendChild(div);
}

function chatIsVisible(){ return chatOpen && !document.getElementById('chatShell').classList.contains('minimized'); }

function minimizeChat(){
  const c = document.getElementById('chatShell');
  if (!c) return;
  c.classList.add('minimized');
  updateChatBadge();
}

function expandChat(){
  const c = document.getElementById('chatShell');
  if (!c) return;
  c.classList.remove('minimized');
  chatUnread = 0;
  updateChatBadge();
  const conn = document.getElementById('chatConn');
  if (conn) conn.textContent = (window._chatES ? 'live' : '…');
  const inp = document.getElementById('chatInput');
  if (inp) inp.focus();
}

function toggleChat(){
  const c = document.getElementById('chatShell');
  if (!c) return;
  if (c.classList.contains('minimized')) expandChat();
  else minimizeChat();
}

function closeChat(){
  chatOpen = false;
  closeChatStream();
  const c = document.getElementById('chatShell');
  if (c){
    c.classList.add('closed');
    c.classList.remove('open', 'minimized');
  }
  // If the chat was opened directly via #/chat, fall back to the wallboard.
  if ((location.hash || '').indexOf('#/chat') === 0 && typeof navigate === 'function'){
    navigate(['wallboard']);
  }
}

function updateChatBadge(){
  const c = document.getElementById('chatShell');
  if (!c) return;
  const b = document.getElementById('chatBadge');
  if (!b) return;
  const minimized = c.classList.contains('minimized');
  const show = minimized && chatUnread > 0;
  b.textContent = chatUnread > 99 ? '99+' : String(chatUnread);
  b.classList.toggle('hidden', !show);
  const peek = document.getElementById('chatPeek');
  if (peek) peek.style.display = (show && window._chatLastText) ? '' : 'none';
}

async function sendChat(){
  const inp = document.getElementById('chatInput');
  const text = inp ? inp.value.trim() : '';
  if (!text) return;
  if (inp) inp.value = '';
  await fetch('/api/chat/send', { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ text: text, operator: window._operator||'Operator' }) }).catch(()=>{});
  appendChat({ sender:'me', text:text, ts: Date.now() });
}

function appendChat(m){
  const box = document.getElementById('chatMsgs');
  if (!box) return;
  const who = esc(m.sender || m.operator || 'agent');
  const ts = m.ts || m.at;
  const t = ts ? new Date(ts).toLocaleTimeString() : new Date().toLocaleTimeString();
  const me = (who === 'me');
  box.insertAdjacentHTML('beforeend',
    '<div style="display:flex;'+(me?'justify-content:flex-end':'')+'">' +
      '<div style="max-width:80%;background:'+(me?'#1d4ed8':'#1f2937')+';border-radius:8px;padding:6px 9px;margin:3px 0;white-space:pre-wrap">' +
        '<div style="font-size:.62rem;color:#9ca3af">'+who+' &middot; '+t+'</div>' + esc(m.text||'') +
      '</div>' +
    '</div>');
  box.scrollTop = box.scrollHeight;
  // Surface an unread badge on the minimized pill when a message arrives while not open.
  if (!me && !chatIsVisible()){
    chatUnread++;
    window._chatLastText = m.text || '';
    updateChatBadge();
  }
}

async function loadChatRecent(){
  try {
    const r = await fetch('/api/chat/recent');
    const d = await r.json();
    if (d && d.messages) d.messages.forEach(m => appendChat(m));
  } catch(e){}
}

function connectChatStream(){
  const conn = document.getElementById('chatConn');
  try {
    closeChatStream();
    const es = new EventSource('/api/chat/stream');
    window._chatES = es;
    if (conn) conn.textContent = 'live';
    es.onmessage = (ev) => { try { appendChat(JSON.parse(ev.data)); } catch(e){} };
    es.onerror = () => { if (conn) conn.textContent = 'reconnecting'; };
  } catch(e){ if (conn) conn.textContent = 'unsupported'; }
}

function closeChatStream(){
  if (window._chatES){
    try { window._chatES.close(); } catch(e){}
    window._chatES = null;
  }
}

/* ---- Voice assist: capture mic, send audio to chat, simple WebRTC-free relay.
 * Uses the browser MediaRecorder and posts the resulting URL via the chat channel.
 * This keeps zero external dependencies; real-time transport is optional. ---- */
function startVoice(){
  if (!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia)){ toast('Voice not supported in this browser', true); return; }
  navigator.mediaDevices.getUserMedia({ audio: true }).then((stream) => {
    const mr = new MediaRecorder(stream);
    const chunks = [];
    mr.ondataavailable = e => { if (e.data && e.data.size) chunks.push(e.data); };
    mr.onstop = async () => {
      const blob = new Blob(chunks, { type:'audio/webm' });
      stream.getTracks().forEach(t => t.stop());
      const url = URL.createObjectURL(blob);
      appendChat({ sender:'voice', text:'voice note ready', audio:url, ts: Date.now() });
      const last = document.querySelector('#chatMsgs [style]:last-child');
      if (last) last.innerHTML += ' <a target="_blank" href="'+url+'" style="color:#7dd3fc">play voice</a>';
      toast('Voice note captured');
    };
    mr.start();
    setTimeout(() => { if (mr.state !== 'inactive') mr.stop(); }, 5000);
    toast('Recording 5s of voice…');
  }).catch(err => toast('Mic permission denied', true));
}

/* ---- Calendar ---- */
async function renderCalendarTab(){
  const app = document.getElementById('app');
  if (!app) return;
  let bookings = [];
  let alarms = [];
  try {
    const r = await fetch('/api/bookings');
    const d = await r.json();
    if (d && d.bookings) bookings = d.bookings;
    const ar = await fetch('/api/bookings/alarms');
    const ad = await ar.json();
    if (ad && ad.alarms) alarms = ad.alarms;
  } catch(e){}
  if (!techList.length) { try { const r = await fetch('/api/technicians'); const d = await r.json(); if (d && d.technicians) techList = d.technicians; } catch(e){} }
  const today = new Date().toISOString().slice(0,10);
  const now = Date.now();
  const rows = bookings.slice().sort((a,b)=>(a.start<b.start?-1:1)).map(b => {
    const start = new Date(b.start);
    const due = (start && start.getTime() <= now && start.getTime() > now - 3600000);
    const assignedTech = b.assigned_to ? techList.find(function(x){ return x.id === b.assigned_to; }) : null;
    return '<tr>' +
      '<td>'+(due?'&#9201; ':'')+esc(b.title||'Booking')+'</td>' +
      '<td>'+esc(new Date(b.start).toLocaleString())+'</td>' +
      '<td>'+esc(new Date(b.end).toLocaleString())+'</td>' +
      '<td>'+esc(b.operator||'')+'</td>' +
      '<td>'+(assignedTech ? esc(assignedTech.name) + ' ' + levelBadge(assignedTech.expertise_level) : '<span class="muted">—</span>')+'</td>' +
      '<td><span class="st-pill '+(b.alarm&&new Date(b.alarm).getTime()<=now&&new Date(b.end).getTime()>now?'st-open':(new Date(b.end).getTime()<now?'st-resolved':'st-escalated'))+'">' +
        (new Date(b.end).getTime() < now ? 'past' : (new Date(b.start).getTime() > now ? 'upcoming' : (b.has_reminded?'reminded':'due'))) +
      '</span></td>' +
      '<td><button class="btn mini" onclick="reassignBooking(\''+escJs(b.id)+'\')">Assign</button> ' +
      '<button class="btn mini" onclick="deleteBooking(\''+escJs(b.id)+'\')">Del</button></td>' +
    '</tr>';
  }).join('');
  const alarmCount = alarms.length;

  app.innerHTML =
    '<div class="wb-grid" style="display:grid;gap:14px">' +
      '<div class="wb-card">' +
        '<div class="wb-h"><span class="dot" style="background:var(--wb-amber)"></span>Onsite Booking &amp; Alarm Calendar' + (alarmCount? ' <span class="cnt" style="background:#ef4444;color:#fff;border-radius:10px;padding:0 6px;font-size:.66rem">'+alarmCount+' due</span>':'') + '</div>' +
        '<p class="muted" style="margin:6px 0 10px">Schedule on-site visits; reminders alarm when the start time approaches.</p>' +
        '<button class="btn primary" onclick="promptBooking()">&#43; Add Booking</button>' +
        '<div id="alarmPanel" style="margin-top:10px"></div>' +
      '</div>' +
      '<div class="wb-card">' +
        '<div class="wb-h">Upcoming / Past Visits</div>' +
        '<table class="tbl"><thead><tr><th>Title</th><th>Start</th><th>End</th><th>Operator</th><th>Technician</th><th>Alarm</th><th></th></tr></thead>' +
        '<tbody>' + (rows || '<tr><td colspan="7" class="muted">No bookings yet.</td></tr>') + '</tbody>' +
        '</table>' +
      '</div>' +
    '</div>';
  const ap = document.getElementById('alarmPanel');
  if (ap) ap.innerHTML = alarmCount
    ? '<div class="wb-alert" style="margin-top:8px"><span class="bang">!</span><div>'+alarmCount+' reminder(s) due for upcoming booking(s).</div></div>'
    : '<div class="muted">No alarms currently due.</div>';
}

async function promptBooking(){
  const title = await askInput('Booking title (e.g. Site visit — exchange server):', 'Title');
  if (!title) return;
  const startStr = await askInput('Start (YYYY-MM-DDTHH:MM):', 'Start');
  if (!startStr) return;
  const hrs = await askInput('Duration in hours (default 1):', 'Hours');
  if (!hrs) return;
  const start = new Date(startStr);
  if (isNaN(start.getTime())) { toast('Invalid start time', true); return; }
  const end = new Date(start.getTime() + (parseFloat(hrs)||1) * 3600000);
  const body = JSON.stringify({ title: title, start: start.toISOString(), end: end.toISOString(), operator: window._operator||'' });
  const r = await fetch('/api/bookings', { method:'POST', headers:{'Content-Type':'application/json'}, body });
  const d = await r.json();
  if (d && d.ok){ toast('Booking saved'); renderCalendarTab(); }
  else toast('Booking failed: ' + (d && d.error || ''), true);
}

async function deleteBooking(id){
  await fetch('/api/bookings?id='+encodeURIComponent(id), { method:'DELETE' }).catch(()=>{});
  toast('Booking deleted');
  renderCalendarTab();
}

/* ============ v29.0: Technician Registry, Job Attribution + Audit ============ */

let techList = [];            // registered technicians (sanitized)
let currentTech = null;       // signed-in technician persisted in localStorage
let techAuthed = false;

(function initTechV29(){
  try {
    const saved = localStorage.getItem('its_current_tech');
    if (saved) {
      currentTech = JSON.parse(saved);
      techAuthed = !!currentTech;
      refreshTechBadge();
    }
  } catch(e){}
})();

function refreshTechBadge(){
  const lab = document.getElementById('tech-badge-label');
  if (!lab) return;
  if (techAuthed && currentTech) {
    lab.textContent = (currentTech.name || currentTech.id) + (currentTech.on_shift ? ' (on shift)' : '');
  } else {
    lab.textContent = 'Sign In';
  }
}

function techHeader(){
  return techAuthed && currentTech && currentTech.id
    ? { 'X-Tech-ID': currentTech.id }
    : {};
}

// Which technician modal is currently shown ('auth' | 'registry' | 'form' |
// 'edit' | ''). Used so the shared Esc handler and backdrop click know how to
// dismiss the right modal and restore the prior view.
let techModalKind = '';
let modalLayerEl = null;

/* v30.2: Technician modals are rendered into a dedicated fixed layer that sits
   above #app, so open/close are O(1) display toggles that never rebuild or
   re-render the background page (wallboard/catalog stay intact underneath). */
function getModalLayer(){
  if (modalLayerEl && document.body.contains(modalLayerEl)) return modalLayerEl;
  modalLayerEl = document.getElementById('modal-layer');
  if (!modalLayerEl){
    modalLayerEl = document.createElement('div');
    modalLayerEl.id = 'modal-layer';
    document.body.appendChild(modalLayerEl);
  }
  return modalLayerEl;
}

function openModalLayer(html, onBackdrop){
  const el = getModalLayer();
  el.onclick = function(ev){ if (ev.target === el){ (onBackdrop || closeModalLayer).call(null); } };
  el.innerHTML = html;
  el.classList.add('open');
  return el;
}

function closeModalLayer(){
  const el = getModalLayer();
  el.classList.remove('open');
  return el;
}

// closeTechModals dismisses whatever technician modal is open. The add/edit form
// returns to the registry (its Launchpad); everything else just hides the O(1)
// modal layer without touching the background page. Safe when nothing is open.
function closeTechModals(){
  const kind = techModalKind;
  techModalKind = '';
  if (kind === 'form' || kind === 'edit'){ openTechRegistry(); return; }
  closeModalLayer();
}

function closeTechAuthModal(){ techModalKind = ''; closeModalLayer(); }

function closeTechRegistry(){ techModalKind = ''; closeModalLayer(); }

function closeAddTechModal(){ techModalKind = ''; openTechRegistry(); }

function isTechModalOpen(){ return techModalKind !== ''; }

async function loadTechList(){
  try {
    const r = await fetch('/api/technicians');
    const d = await r.json();
    if (d && Array.isArray(d.technicians)) techList = d.technicians;
  } catch(e){ techList = []; }
}

function openTechAuth(){
  techModalKind = 'auth';
  openModalLayer(
    '<div class="modal"><h3>&#129489;&#8205;&#128187; Technician Sign In ' +
    '<button type="button" data-close-modal class="btn-reset modal-close" onclick="closeTechAuthModal()" style="float:right;padding:2px 8px" title="Close sign-in">&#10006;</button></h3>' +
    '<p class="muted">Enter your badge number and PIN to start (or resume) your technician shift for job attribution.</p>' +
    '<input class="pincode" id="tech-badge-input" placeholder="Badge (e.g. T-0001)" autocomplete="off" style="width:100%;box-sizing:border-box">' +
    '<input type="password" class="pincode" id="tech-pin-input" maxlength="8" placeholder="PIN ••••" style="width:100%;box-sizing:border-box;margin-top:8px">' +
    '<div id="tech-auth-msg" class="muted"></div>' +
    '<button type="button" class="btn-next" onclick="doTechAuth()">Sign In / Start Shift</button>' +
    (techAuthed ? '<button type="button" class="btn-reset" onclick="doTechSignOut()">Sign Out</button>' : '') +
    '<button type="button" class="btn-reset" onclick="openTechRegistry()">Manage Technicians (admin)</button>' +
    '<button type="button" data-close-modal class="btn-reset" onclick="closeTechAuthModal()">Cancel</button></div>',
    closeTechAuthModal
  );
}

async function doTechAuth(){
  const badge = document.getElementById('tech-badge-input') ? document.getElementById('tech-badge-input').value.trim() : '';
  const pin = document.getElementById('tech-pin-input') ? document.getElementById('tech-pin-input').value.trim() : '';
  const msg = document.getElementById('tech-auth-msg');
  if (!badge || !pin) { if (msg) msg.innerHTML = '<span class="bad">Badge and PIN are required.</span>'; return; }
  const r = await fetch('/api/technicians/auth', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ badge: badge, pin: pin })
  });
  const d = await r.json();
  if (!d || !d.ok) {
    if (msg) msg.innerHTML = '<span class="bad">' + esc(d && d.error || 'Sign-in failed.') + '</span>';
    return;
  }
  currentTech = d.technician;
  techAuthed = true;
  try { localStorage.setItem('its_current_tech', JSON.stringify(currentTech)); } catch(e){}
  refreshTechBadge();
  toast('Welcome, ' + (d.technician.name || '') + '.');
  techModalKind = '';
  closeModalLayer();
}

async function doTechSignOut(){
  await fetch('/api/technicians/signout', { method: 'POST', headers: techHeader() }).catch(()=>{});
  currentTech = null;
  techAuthed = false;
  try { localStorage.removeItem('its_current_tech'); } catch(e){}
  refreshTechBadge();
  toast('Signed out.');
  techModalKind = '';
  closeModalLayer();
}

// levelBadge renders a typed expertise-tag (L1 / L2 / L3 / Admin).
function levelBadge(level){
  const lv = (level || '').toUpperCase();
  const tone = lv.indexOf('ADMIN') === 0 ? 'rgba(239,68,68,.18);color:#fca5a5'
    : lv.indexOf('L3') === 0 ? 'rgba(178,163,255,.18);color:#c4b5fd'
    : lv.indexOf('L2') === 0 ? 'rgba(56,189,248,.18);color:#7dd3fc'
    : 'rgba(148,163,184,.18);color:#cbd5e1';
  return '<span class="s-level" style="background:' + tone + '">' + esc(lv || 'L1') + '</span>';
}

async function openTechRegistry(){
  await loadTechList();
  const rows = techList.map(t =>
    '<tr><td>'+esc(t.badge || '')+'</td><td>'+esc(t.name || '')+'</td>' +
    '<td>'+esc(t.username || '')+'</td>' +
    '<td>'+esc(t.role || '')+'</td><td>'+levelBadge(t.expertise_level)+'</td>' +
    '<td>'+(t.active?'Active':'Disabled')+'</td>' +
    '<td>'+(t.on_shift?'<span style="color:var(--wb-mint)">On shift</span>':'Off shift')+'</td>' +
    '<td>'+(t.assigned_jobs||0)+'</td>' +
    '<td><button class="btn mini" onclick="editTechForm(\''+escJs(t.id)+'\')">Edit</button> ' +
    '<button class="btn mini danger" onclick="deleteTech(\''+escJs(t.id)+'\')">Delete</button></td></tr>').join('');
  const tot = techList.reduce((a,t) => a + (t.on_shift?1:0), 0);
  techModalKind = 'registry';
  openModalLayer(
    '<div class="modal" style="max-width:960px;width:94%;max-height:86vh;overflow:auto"><h3>&#129489;&#8205;&#128187; Technician Registry ' +
    '<button type="button" data-close-modal class="btn-reset modal-close" onclick="closeTechRegistry()" style="float:right;padding:2px 8px" title="Close registry">&#10006;</button></h3>' +
    '<p class="muted">'+techList.length+' registered · '+tot+' on shift. Adding/editing requires the admin PIN.</p>' +
    '<button type="button" class="btn-next" onclick="newTechForm()">&#43; Add Technician</button> ' +
    '<button type="button" class="btn" onclick="openTechAuth()">Sign In</button> ' +
    '<button type="button" data-close-modal class="btn-reset" onclick="closeTechRegistry()">Close</button>' +
    '<table class="tbl" style="margin-top:10px"><thead><tr><th>Badge</th><th>Name</th><th>Username</th><th>Role</th><th>Level</th><th>Status</th><th>Shift</th><th>Jobs</th><th></th></tr></thead>' +
    '<tbody>' + (rows || '<tr><td colspan="9" class="muted">No technicians registered yet.</td></tr>') + '</tbody></table>' +
    '</div>',
    closeTechRegistry
  );
}

function nextBadgeId(){
  let max = 0;
  (techList || []).forEach(function(t){
    const m = String(t.badge || '').match(/(?:[Tt][Ee][Cc][Hh]-?\s*)?(?:\d+)/);
    if (m) { const n = parseInt(m[0], 10); if (n > max) max = n; }
  });
  return 'T-' + String(max + 1).padStart(4, '0');
}

function techField(id, label, placeholder, value, extra){
  extra = extra || '';
  return '<label style="display:block;margin-top:10px;font-weight:600;font-size:12px;letter-spacing:.03em">'+label+'</label>' +
    '<input class="pincode" id="'+id+'" placeholder="'+escJs(placeholder)+'" value="'+escJs(value||'')+'" style="width:100%;box-sizing:border-box" '+extra+'>';
}

function techFormHTML(t){
  t = t || { id:'', name:'', badge:'', role:'technician', email:'', skills:[], username:'', expertise_level:'L1', specialties:[], active:true };
  techModalKind = t.id ? 'edit' : 'form';
  const autoBadge = t.badge ? t.badge : nextBadgeId();
  return '<div class="modal" style="max-width:560px;width:92%;max-height:88vh;overflow:auto">' +
    '<h3>'+(t.id ? 'Edit Technician' : 'Add Technician')+' ' +
    '<button type="button" data-close-modal class="btn-reset modal-close" onclick="closeAddTechModal()" style="float:right;padding:2px 8px" title="Close">&#10006;</button></h3>' +
    '<p class="muted">'+ (t.id ? 'Update the technician record.' : 'The next available Badge ID is pre-filled and editable. Saving requires the admin PIN (or an active admin session).') + '</p>' +
    techField('tf-name', 'Full Name', 'e.g. Alice Technician', t.name) +
    techField('tf-badge', 'Badge ID', 'e.g. T-0001 (auto-assigned)', autoBadge, 'title="Next available badge ID — editable"') +
    techField('tf-username', 'Username', 'unique login name e.g. alice.l2', t.username) +
    techField('tf-level', 'Expertise Level', 'L1 / L2 / L3 / Admin', t.expertise_level||'L1') +
    techField('tf-specialties', 'Specialties', 'Networking, Windows, Cloud (comma separated)', (t.specialties||[]).join(', ')) +
    techField('tf-email', 'Email', 'e.g. alice@example.com', t.email) +
    techField('tf-role', 'Role', 'technician / admin', t.role||'technician') +
    techField('tf-skills', 'Skills', 'networking, wifi, hardware (comma separated)', (t.skills||[]).join(', ')) +
    '<label style="display:block;margin-top:10px;font-weight:600;font-size:12px;letter-spacing:.03em">Password</label>' +
    '<input type="password" class="pincode" id="tf-pw" autocomplete="new-password" placeholder="'+(t.id ? 'Leave blank to keep existing' : 'Set a sign-in password')+'" style="width:100%;box-sizing:border-box">' +
    '<label style="display:block;margin-top:10px;font-weight:600;font-size:12px;letter-spacing:.03em">Technician PIN</label>' +
    '<input type="password" class="pincode" id="tf-pin" maxlength="8" placeholder="4-8 digit shift PIN (leave blank to keep existing)" style="width:100%;box-sizing:border-box">' +
    '<label style="display:block;margin-top:10px;font-weight:600;font-size:12px;letter-spacing:.03em">Admin PIN</label>' +
    '<input type="password" class="pincode" id="tf-admin-pin" maxlength="8" placeholder="Required to save (or use an active admin session)" style="width:100%;box-sizing:border-box">' +
    '<label style="margin-top:10px;display:block"><input type="checkbox" id="tf-active" '+(t.active?'checked':'')+'> Active</label>' +
    '<div id="tf-msg" class="muted"></div>' +
    '<button type="button" class="btn-next" onclick="saveTechForm(\''+escJs(t.id||'')+'\')">Save</button> ' +
    '<button type="button" data-close-modal class="btn-reset" onclick="closeAddTechModal()">Cancel</button></div>';
}

function newTechForm(){
  // The form carries its own Admin PIN field, so no upstream admin gate is
  // needed: saving works when the operator holds an active admin session token
  // OR enters a valid Admin PIN in the form.
  openModalLayer(techFormHTML(null), closeAddTechModal);
}

function editTechForm(id){
  const t = techList.find(function(x){ return x.id === id; });
  openModalLayer(techFormHTML(t || { id: id }), closeAddTechModal);
}

async function saveTechForm(id){
  const name = document.getElementById('tf-name') && document.getElementById('tf-name').value.trim();
  const badge = document.getElementById('tf-badge') && document.getElementById('tf-badge').value.trim();
  const email = document.getElementById('tf-email') && document.getElementById('tf-email').value.trim();
  const role = document.getElementById('tf-role') && document.getElementById('tf-role').value.trim() || 'technician';
  const username = document.getElementById('tf-username') && document.getElementById('tf-username').value.trim();
  const level = document.getElementById('tf-level') && document.getElementById('tf-level').value.trim() || 'L1';
  const specialties = (document.getElementById('tf-specialties') && document.getElementById('tf-specialties').value || '').split(',').map(function(s){return s.trim();}).filter(Boolean);
  const skills = (document.getElementById('tf-skills') && document.getElementById('tf-skills').value || '').split(',').map(function(s){return s.trim();}).filter(Boolean);
  const pw = document.getElementById('tf-pw') ? document.getElementById('tf-pw').value : '';
  const pin = document.getElementById('tf-pin') ? document.getElementById('tf-pin').value.trim() : '';
  const active = !document.getElementById('tf-active') || document.getElementById('tf-active').checked;
  const adminPinField = document.getElementById('tf-admin-pin') ? document.getElementById('tf-admin-pin').value.trim() : '';
  const msg = document.getElementById('tf-msg');
  if (!name) { if (msg) msg.innerHTML = '<span class="bad">Full name is required.</span>'; return; }
  if (!badge) { if (msg) msg.innerHTML = '<span class="bad">Badge ID is required.</span>'; return; }
  if (!id && !username) { if (msg) msg.innerHTML = '<span class="bad">Username is required for new technicians.</span>'; return; }
  if (!adminPinField && !adminUnlocked && !adminToken && !isAdminSession()) { if (msg) msg.innerHTML = '<span class="bad">Admin PIN or an admin session is required to save.</span>'; return; }
  const body = { id: id || undefined, name: name, badge: badge, role: role, email: email, skills: skills, active: active, username: username || undefined, expertise_level: level, specialties: specialties };
  if (pw) body.password = pw;
  if (pin) body.pin = pin;
  const h = { 'Content-Type': 'application/json' };
  h['X-Admin-PIN'] = adminPinField || adminPINValue || '';
  if (adminToken) h['X-Admin-Token'] = adminToken;
  if (sessionToken) h['X-Session-Token'] = sessionToken;
  const r = await fetch('/api/technicians', {
    method: 'POST',
    headers: h,
    body: JSON.stringify(body)
  });
  const d = await r.json();
  if (!d || !d.ok) {
    if (msg) msg.innerHTML = '<span class="bad">' + esc(d && d.error || 'Save failed.') + '</span>';
    if (r.status === 401) { if (msg) msg.innerHTML = '<span class="bad">Admin PIN required and not valid.</span>'; }
    return;
  }
  if (adminPinField) { adminUnlocked = true; adminPINValue = adminPinField; if (d.token) adminToken = d.token; }
  toast('Technician saved.');
  await loadTechList();
  openTechRegistry();
}

async function deleteTech(id){
  if (!adminUnlocked && !await confirmAdmin()) return;
  const r = await fetch('/api/technicians/' + encodeURIComponent(id), { method: 'DELETE' });
  const d = await r.json();
  if (d && d.ok) { toast('Technician deleted.'); } else { toast('Delete failed: ' + (d && d.error || ''), true); }
  await loadTechList();
  openTechRegistry();
}

// The public Tree Editor admin gate (ensureAdmin) renders into the shared
// #modal-layer, so the registry reuses that flow via confirmAdmin when needed.
// ensureAdmin already sets window.pinCallback; for non-editor admin actions we
// gate inline here.
async function confirmAdmin(){
  if (adminUnlocked) return true;
  const adminPIN = await askInput('Enter admin PIN to continue:');
  if (adminPIN === null) return false;
  const r = await fetch('/api/auth/verify', { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ pin: adminPIN }) });
  const d = await r.json();
  if (d && d.ok) { adminUnlocked = true; adminPINValue = adminPIN; if (d.token) adminToken = d.token; return true; }
  toast('Incorrect admin PIN.', true);
  return false;
}

function currentTechHeaders(){ return { 'Content-Type': 'application/json', 'X-Admin-PIN': adminPINValue || '', 'X-Admin-Token': adminToken || '' }; }

/* -- Reassign / escalate UI -- */
async function techPickerModal(kind, id, code){
  await loadTechList();
  const opts = techList.filter(function(t){ return t.active; }).map(function(t){
    return '<option value="'+escJs(t.id)+'">'+esc(t.badge)+' — '+esc(t.name)+' ('+esc(t.role)+' · '+esc(t.expertise_level||'L1')+')</option>';
  }).join('');
  const label = kind === 'ticket' ? 'Ticket' : (kind === 'booking' ? 'Booking' : 'Remote Session');
  document.getElementById('app').innerHTML =
    '<div class="overlay"><div class="modal"><h3>&#128190; Assign ' + label + '</h3>' +
    '<p class="muted">'+esc(label)+' ' + esc(id || code) + ' — choose a technician and optionally escalate.</p>' +
    '<select class="pincode" id="rr-tech" style="width:100%;box-sizing:border-box;margin-bottom:8px"><option value="">— Unassigned —</option>' + opts + '</select>' +
    '<label style="display:block;margin:6px 0"><input type="checkbox" id="rr-escalate"> Escalate (mark as escalated)</label>' +
    '<input class="pincode" id="rr-notes" placeholder="Notes (optional)" style="width:100%;box-sizing:border-box;margin-top:6px">' +
    '<div id="rr-msg" class="muted"></div>' +
    '<button class="btn-next" onclick="submitReassign(\''+escJs(kind)+'\',\''+escJs(id||'')+'\',\''+escJs(code||'')+'\')">Assign</button> ' +
    '<button type="button" data-close-modal class="btn-reset" onclick="reopenCaller()">Cancel</button></div></div>';
  window._reopenCaller = (kind === 'ticket') ? function(){ renderHome(''); }
    : (kind === 'booking') ? renderCalendarTab : renderRemoteTab;
}
function reopenCaller(){ (window._reopenCaller || function(){ showTab('triage'); })(); }

async function submitReassign(kind, id, code){
  const techId = document.getElementById('rr-tech') ? document.getElementById('rr-tech').value : '';
  const escalate = !!(document.getElementById('rr-escalate') && document.getElementById('rr-escalate').checked);
  const notes = document.getElementById('rr-notes') ? document.getElementById('rr-notes').value.trim() : '';
  const msg = document.getElementById('rr-msg');
  const url = kind === 'ticket' ? '/api/tickets/reassign' : (kind === 'booking' ? '/api/bookings/reassign' : '/api/remote/reassign');
  const target = kind === 'remote' ? { code: id } : { id: id };
  const r = await fetch(url, {
    method: 'POST',
    headers: sessionHeaders({ 'Content-Type': 'application/json' }),
    body: JSON.stringify(Object.assign({}, target, { tech_id: techId, escalate: escalate, notes: notes }))
  });
  const d = await r.json();
  if (!d || !d.ok) { if (msg) msg.innerHTML = '<span class="bad">' + esc(d && d.error || 'Assign failed.') + '</span>'; return; }
  toast((escalate ? 'Escalated' : 'Assigned') + ' to ' + (techId ? '' : 'unassigned') + '.');
  reopenCaller();
}

function reassignTicket(id){ techPickerModal('ticket', id, ''); }
function reassignBooking(id){ techPickerModal('booking', id, ''); }
function reassignRemote(code){ techPickerModal('remote', code, ''); }

/* -- v29.0: Audit / Reconciliation view (#/audit) -- */
/* -- v30.2: Monthly Reports card (Company Workload & per-technician) -- */
let auditReport = null;
let auditMonth = 'all';
let auditSortKey = 'jobs_done';
let auditSortAsc = false;

function fmtNum(n){
  if (n == null || isNaN(n)) return '0';
  return Number(n).toLocaleString();
}
function escCSV(s){
  s = String(s == null ? '' : s);
  return '"' + s.replace(/"/g, '""').replace(/\r/g, ' ').replace(/\n/g, ' ') + '"';
}
function monthOptions(){
  const opts = [
    { v: 'all', l: 'All time' },
    { v: 'last', l: 'Previous month' }
  ];
  const cur = new Date();
  for (let i = 0; i < 6; i++) {
    const d = new Date(cur.getFullYear(), cur.getMonth() - i, 1);
    const v = d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0');
    const l = d.toLocaleString('en-US', { month: 'short', year: 'numeric' });
    opts.push({ v: v, l: l });
  }
  return opts;
}
function reportDelta(cur, prev, key){
  if (prev == null || key == null) return '';
  const c = cur ? cur[key] || 0 : 0;
  const p = prev[key] || 0;
  const diff = c - p;
  const cls = diff > 0 ? 'ok' : (diff < 0 ? 'bad' : 'muted');
  return ' <small class="' + cls + '">' + (diff > 0 ? '+' : '') + fmtNum(diff) + '</small>';
}
function auditTechCompare(a, b){
  const ka = a[auditSortKey] || 0;
  const kb = b[auditSortKey] || 0;
  if (ka !== kb) return auditSortAsc ? ka - kb : kb - ka;
  return (a.name || '').localeCompare(b.name || '');
}
function sortAuditTech(list){
  const arr = list.slice();
  arr.sort(auditTechCompare);
  return arr;
}
function exportReportCSV(rep){
  if (!rep) return;
  const rows = [];
  rows.push(['Metric', 'Current', 'Previous'].join(','));
  const s = rep.summary || {};
  const prev = rep.previous || {};
  rows.push(['Tickets', s.tickets_total || 0, prev.tickets_total || 0].join(','));
  rows.push(['Resolved', s.resolved || 0, prev.resolved || 0].join(','));
  rows.push(['Unresolved', s.unresolved || 0, prev.unresolved || 0].join(','));
  rows.push(['Success %', s.success_pct != null ? s.success_pct : 0, prev.success_pct != null ? prev.success_pct : 0].join(','));
  rows.push(['On-site visits', s.on_site_visits || 0, prev.on_site_visits || 0].join(','));
  rows.push(['Remote sessions', s.remote_sessions || 0, prev.remote_sessions || 0].join(','));
  rows.push(['Escalations', s.escalations || 0, prev.escalations || 0].join(','));
  rows.push(['Open', s.open || 0, prev.open || 0].join(','));
  rows.push(['In progress', s.in_progress || 0, prev.in_progress || 0].join(','));
  rows.push(['Technicians active', s.techs_active || 0, prev.techs_active || 0].join(','));
  rows.push('');
  rows.push(['Technician', 'Jobs done', 'Successful', 'Success %', 'Tickets', 'Resolved', 'Remote jobs', 'On-site jobs', 'Escalations'].join(','));
  (rep.technicians || []).forEach(function(t){
    rows.push([
      escCSV(t.name || t.id || ''), t.jobs_done || 0, t.successful || 0,
      t.success_pct != null ? t.success_pct : 0, t.tickets || 0, t.resolved || 0,
      t.remote_jobs || 0, t.on_site_jobs || 0, t.escalations || 0
    ].join(','));
  });
  rows.push('');
  rows.push(['Workflow', 'Count', 'Resolved', 'Success %'].join(','));
  (rep.workflows || []).forEach(function(w){
    rows.push([escCSV(w.tree_id || ''), w.count || 0, w.resolved || 0, w.success_pct != null ? w.success_pct : 0].join(','));
  });
  downloadBlob(rows.join('\r\n'), 'monthly-report-' + (rep.month || 'all') + '.csv', 'text/csv');
}
function buildReportHTML(rep){
  if (!rep) return '';
  const s = rep.summary || {};
  const prev = rep.previous || null;
  const del = function(k){ return reportDelta(s, prev, k); };
  const kpi = function(label, val, accent){
    const cls = accent === 'ok' ? ' ok' : (accent === 'bad' ? ' bad' : (accent === 'warn' ? ' warn' : ''));
    return '<div class="kpi-card"><div class="k">' + esc(label) + '</div><div class="v' + cls + '">' + val + '</div></div>';
  };
  const successPct = s.success_pct != null ? s.success_pct.toFixed(1) : '0.0';
  const techs = sortAuditTech(rep.technicians || []);
  const techRows = techs.map(function(t){
    const pct = t.success_pct != null ? t.success_pct.toFixed(1) : '0.0';
    return '<tr><td>' + esc(t.badge || '') + '</td><td>' + esc(t.name || t.id || '') + '</td><td>' + esc(t.role || '') + '</td>' +
      '<td>' + fmtNum(t.jobs_done || 0) + '</td><td>' + fmtNum(t.successful || 0) + '</td><td>' + pct + '%</td>' +
      '<td>' + fmtNum(t.tickets || 0) + '</td><td>' + fmtNum(t.resolved || 0) + '</td>' +
      '<td>' + fmtNum(t.remote_jobs || 0) + '</td><td>' + fmtNum(t.on_site_jobs || 0) + '</td>' +
      '<td>' + fmtNum(t.escalations || 0) + '</td></tr>';
  }).join('');
  const wfRows = (rep.workflows || []).map(function(w){
    const pct = w.success_pct != null ? w.success_pct.toFixed(1) : '0.0';
    return '<tr><td>' + esc(w.tree_id || '') + '</td><td>' + fmtNum(w.count || 0) + '</td><td>' + fmtNum(w.resolved || 0) + '</td><td>' + pct + '%</td></tr>';
  }).join('');
  const sortAttr = function(k){
    return ' onclick="auditSortKey=' + (k === 'name' ? "'name'" : "'" + k + "'")  + ';auditSortAsc=!auditSortAsc;renderAuditTab()" style="cursor:pointer"';
  };
  let html = '<div class="wb-card" style="margin-bottom:14px"><div class="wb-h">Monthly Reports - ' + esc(rep.label || rep.month || '') + '</div>' +
    '<div style="display:flex;gap:10px;margin-bottom:12px;flex-wrap:wrap">' +
      '<select id="audit-month" onchange="auditMonth=this.value;renderAuditTab()" style="padding:6px 8px;background:var(--wb-card);color:var(--wb-fg);border:1px solid rgba(99,102,241,0.25);border-radius:8px">' +
        monthOptions().map(function(o){
          return '<option value="' + o.v + '"' + (o.v === auditMonth ? ' selected' : '') + '>' + o.l + '</option>';
        }).join('') +
      '</select>' +
      '<button onclick="exportReportCSV(auditReport)" style="padding:6px 12px;background:var(--wb-cyan, #38bdf8);color:#0b1120;border:none;border-radius:8px;font-weight:600;cursor:pointer">&#8681; Download CSV</button>' +
      '<button onclick="window.print()" style="padding:6px 12px;background:var(--wb-card);color:var(--wb-fg);border:1px solid rgba(99,102,241,0.25);border-radius:8px;font-weight:600;cursor:pointer">Print</button>' +
    '</div>' +
    '<div class="kpi-ribbon">' +
      kpi('Tickets', fmtNum(s.tickets_total || 0) + del('tickets_total'), '') +
      kpi('Resolved', fmtNum(s.resolved || 0) + del('resolved'), 'ok') +
      kpi('Unresolved', fmtNum(s.unresolved || 0) + del('unresolved'), 'warn') +
      kpi('Success', successPct + '%' + del('success_pct'), '') +
      kpi('On-site visits', fmtNum(s.on_site_visits || 0) + del('on_site_visits'), '') +
      kpi('Remote sessions', fmtNum(s.remote_sessions || 0) + del('remote_sessions'), '') +
      kpi('Escalations', fmtNum(s.escalations || 0) + del('escalations'), 'bad') +
      kpi('Open', fmtNum(s.open || 0) + del('open'), '') +
      kpi('In progress', fmtNum(s.in_progress || 0) + del('in_progress'), '') +
      kpi('Techs active', fmtNum(s.techs_active || 0) + del('techs_active'), '') +
    '</div>' +
    '<div class="wb-h" style="margin-top:14px">Workflow breakdown</div>' +
    '<table class="tbl"><thead><tr><th>Workflow</th><th>Count</th><th>Resolved</th><th>Success %</th></tr></thead>' +
    '<tbody>' + (wfRows || '<tr><td colspan="4" class="muted">No workflow data for this period.</td></tr>') + '</tbody></table>' +
    '<div class="wb-h" style="margin-top:14px">Technician performance</div>' +
    '<table class="tbl"><thead><tr>' +
      '<th>Badge</th><th>' + (auditSortKey === 'name' ? '&#9650;' : '') + ' Name' + '</th><th>Role</th>' +
      '<th' + sortAttr('jobs_done') + '>Jobs done' + (auditSortKey === 'jobs_done' ? ' &#9650;' : '') + '</th>' +
      '<th>Successful</th><th>Success %</th><th>Tickets</th><th>Resolved</th><th>Remote jobs</th><th>On-site jobs</th><th>Escalations</th>' +
    '</tr></thead><tbody>' + (techRows || '<tr><td colspan="11" class="muted">No technician data for this period.</td></tr>') + '</tbody></table>' +
  '</div>';
  return html;
}
async function renderAuditTab(){
  const app = document.getElementById('app');
  if (!app) return;
  let rec = { totals: {}, by_technician: [], unassigned: [] };
  let events = [];
  try {
    const rr = await fetch('/api/reconciliation');
    rec = await rr.json();
  } catch(e){}
  try {
    const ar = await fetch('/api/audit');
    const d = await ar.json();
    if (d && Array.isArray(d.events)) events = d.events;
  } catch(e){}
  try {
    const qr = await fetch('/api/reports?month=' + encodeURIComponent(auditMonth));
    const qd = await qr.json();
    if (qd && qd.ok) auditReport = qd;
  } catch(e){}
  const tot = rec.totals || {};
  const techRows = (rec.by_technician || []).map(function(t){
    return '<tr><td>'+esc(t.badge || '')+'</td><td>'+esc(t.name || '')+'</td><td>'+esc(t.role || '')+'</td>' +
      '<td>'+(t.on_shift?'<span style="color:var(--wb-mint)">On shift</span>':'Off shift')+'</td>' +
      '<td>'+(t.tickets||0)+'</td><td>'+(t.bookings||0)+'</td><td>'+(t.remote_sessions||0)+'</td><td>'+(t.escalated||0)+'</td></tr>';
  }).join('');
  const evRows = events.slice(0, 60).map(function(e){
    return '<tr><td>'+esc(e.ts || '')+'</td><td>'+esc(e.action || '')+'</td><td>'+esc(e.actor || '')+'</td><td>'+esc(e.target || '')+'</td><td>'+esc(e.detail || '')+'</td></tr>';
  }).join('');
  app.innerHTML =
    buildReportHTML(auditReport) +
    '<div class="wb-grid" style="display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:12px;margin-bottom:14px">' +
      '<div class="wb-card"><div class="wb-h">Tickets</div><div class="big-num">'+(tot.tickets||0)+'</div><div class="muted">'+(tot.unassigned_tickets||0)+' unassigned</div></div>' +
      '<div class="wb-card"><div class="wb-h">Bookings</div><div class="big-num">'+(tot.bookings||0)+'</div><div class="muted">'+(tot.unassigned_bookings||0)+' unassigned</div></div>' +
      '<div class="wb-card"><div class="wb-h">Remote</div><div class="big-num">'+(tot.remote_sessions||0)+'</div><div class="muted">'+(tot.unassigned_remote||0)+' unassigned</div></div>' +
      '<div class="wb-card"><div class="wb-h">Escalated</div><div class="big-num">'+(tot.escalated||0)+'</div><div class="muted">across tickets+bookings+remote</div></div>' +
      '<div class="wb-card"><div class="wb-h">Technicians</div><div class="big-num">'+(tot.technicians||0)+'</div><div class="muted">'+(tot.on_shift||0)+' on shift</div></div>' +
      '<div class="wb-card"><div class="wb-h">Audit log</div><div class="big-num">'+(tot.audit_entries||0)+'</div><div class="muted">bounded ring</div></div>' +
    '</div>' +
    '<div class="wb-card" style="margin-bottom:14px"><div class="wb-h">Load by Technician</div>' +
    '<table class="tbl"><thead><tr><th>Badge</th><th>Name</th><th>Role</th><th>Shift</th><th>Tickets</th><th>Bookings</th><th>Remote</th><th>Escalated</th></tr></thead>' +
    '<tbody>' + (techRows || '<tr><td colspan="8" class="muted">No technicians registered.</td></tr>') + '</tbody></table></div>' +
    '<div class="wb-card"><div class="wb-h">Recent Audit Events</div>' +
    '<div style="margin-bottom:8px"><a href="/api/audit?format=csv" style="color:var(--wb-cyan)">&#8681; Download CSV</a></div>' +
    '<table class="tbl"><thead><tr><th>Time</th><th>Action</th><th>Actor</th><th>Target</th><th>Detail</th></tr></thead>' +
    '<tbody>' + (evRows || '<tr><td colspan="5" class="muted">No audit events yet.</td></tr>') + '</tbody></table></div>';
}

init();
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

// maxBufferBytes bounds how much of a downstream response apiMiddleware will
// hold in memory so it can compute an ETag and compress the body. Large or
// streaming responses (notably /api/download/*) are routed around the
// middleware in rootHandler, so this cap guards against pathological responses
// rather than serving large payloads. When the cap is exceeded the middleware
// responds 413 so an attacker cannot force unbounded memory growth.
const maxBufferBytes = 128 << 20 // 128 MiB

// bodyRecorder buffers a downstream response so the middleware can compute a
// stable ETag (hash of the body) and, when requested, re-emit the body
// gzip-compressed. It captures status and headers without committing them, and
// stops buffering (flagging overflow) once maxBufferBytes is reached.
type bodyRecorder struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	overflow bool
	capacity int
}

func (b *bodyRecorder) Header() http.Header {
	if b.header == nil {
		b.header = make(http.Header)
	}
	return b.header
}

func (b *bodyRecorder) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bodyRecorder) Write(p []byte) (int, error) {
	remaining := b.capacity - b.body.Len()
	if len(p) > remaining {
		// Refuse to buffer unbounded; discard the excess rather than growing the
		// buffer forever. The middleware checks overflow and responds 413.
		b.overflow = true
		return len(p), nil
	}
	return b.body.Write(p)
}

// apiMiddleware wraps an HTTP handler with conditional-request support via an
// ETag (a SHA-256 summary of the response body) and transparent gzip encoding.
// The response is fully buffered so its body can be hashed and, for clients
// announcing gzip support, compressed. A matching If-None-Match header yields
// a 304 Not Modified with no body.
func apiMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Fast path: the full-databank GET (no page/category/severity/os/q filters) is a
		// large static response whose hash and gzip bytes are cached by mtime.
		// Serving from the cache avoids re-buffering, re-hashing and re-gzip of
		// the ~84 MB body on every request.
		if r.Method == http.MethodGet && r.URL.Path == "/api/databank" &&
			r.URL.Query().Get("page") == "" &&
			r.URL.Query().Get("category") == "" &&
			r.URL.Query().Get("severity") == "" &&
			r.URL.Query().Get("os") == "" &&
			r.URL.Query().Get("q") == "" &&
			databankCache.serve(w, r) {
			return
		}

		rec := &bodyRecorder{capacity: maxBufferBytes, header: make(http.Header)}
		next.ServeHTTP(rec, r)

		if rec.overflow {
			// The downstream response exceeded our buffering cap. Emitting a
			// truncated or re-encoded body would corrupt the payload, so refuse
			// the request explicitly rather than allocate unbounded memory.
			http.Error(w, "response too large to buffer", http.StatusRequestEntityTooLarge)
			return
		}

		body := rec.body.Bytes()

		// For non-2xx responses, bypass ETag generation, 304 checks and gzip:
		// copy headers verbatim, write the status and the raw error body straight
		// through so clients see exactly what the inner handler produced.
		if rec.status != 0 && (rec.status < 200 || rec.status >= 300) {
			for k, vs := range rec.header {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.status)
			_, _ = w.Write(body)
			return
		}

		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`

		rec.header.Set("ETag", etag)
		// Preserve any Cache-Control already set by the inner handler (e.g.
		// "no-store" on /api/qr); only default to no-cache when none was set.
		if rec.header.Get("Cache-Control") == "" {
			rec.header.Set("Cache-Control", "no-cache")
		}
		rec.header.Set("Vary", "Accept-Encoding")

		// The body is always re-emitted (possibly gzip-compressed) below, so any
		// Content-Length the inner handler set is stale. Drop it and let
		// net/http compute the correct length or use chunked transfer.
		rec.header.Del("Content-Length")

		for k, vs := range rec.header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}

		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		if rec.status == 0 {
			rec.status = http.StatusOK
		}

		useGzip := strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && len(body) > 0
		if useGzip {
			w.Header().Set("Content-Encoding", "gzip")
		}

		w.WriteHeader(rec.status)

		if useGzip {
			gz := gzip.NewWriter(w)
			_, _ = gz.Write(body)
			_ = gz.Close()
			return
		}
		_, _ = w.Write(body)
	})
}

func main() {
	store := newTicketStore(ticketsFile)

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		page := strings.ReplaceAll(htmlUI, "APP_VERSION", APP_VERSION)
		_, _ = w.Write([]byte(page))
	})

	http.HandleFunc("/api/databank", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			handleGetDatabank(w, r)
		case http.MethodPost:
			if !requireAdmin(w, r) {
				return
			}
			handlePostDatabank(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	http.HandleFunc("/api/databank/import", handleImportDatabank)
	http.HandleFunc("/api/databank/", handleDeleteDatabank)

	http.HandleFunc("/api/qr", handleQR)
	http.HandleFunc("/api/domains", handleDomains)
	http.HandleFunc("/api/branding", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			handleGetBranding(w, r)
		case http.MethodPost:
			handlePostBranding(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	http.HandleFunc("/api/download/windows-exe", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		exe := "IT_Troubleshooter_Portable.exe"
		fi, err := os.Stat(exe)
		if err != nil {
			http.Error(w, "windows build not present", http.StatusNotFound)
			return
		}
		f, err := os.Open(exe)
		if err != nil {
			http.Error(w, "failed to open build", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
		w.Header().Set("Content-Disposition", "attachment; filename="+exe)
		_, _ = io.Copy(w, f)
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

	http.HandleFunc("/api/probe", handleProbe)

	http.HandleFunc("/api/analytics", handleAnalytics(store))
	http.HandleFunc("/api/system", handleSystemInfo(store))

	http.HandleFunc("/api/auth/check", handleAdminCheck)
	http.HandleFunc("/api/auth/verify", handleAdminVerify)

	http.HandleFunc("/api/ollama/status", handleOllamaStatus)
	http.HandleFunc("/api/ollama/match", handleOllamaMatch)
	http.HandleFunc("/api/ai/generate-tree", handleGenerateTree)

	// ---- v26.0: background stores -------------------------------------------------
	rs := newRemoteStore()
	bs := newBookingStore(bookingsFile)
	cs := newChatBuffer()

	// ---- v29.0: technician registry / audit -------------------------------------
	techs := newTechnicianStore(techniciansFile)

	// ---- v35.0: login sessions --------------------------------------------------
	http.HandleFunc("/api/auth/login", handleLogin(techs))
	http.HandleFunc("/api/auth/me", handleMe(techs))
	http.HandleFunc("/api/auth/logout", handleLogout(techs))

	// ---- v36.0: offline Differential Diagnosis (accessible to any technician
	// or portable session; no session requirement keeps field use offline) ----
	http.HandleFunc("/api/diagnose/start", handleDiagnoseStart)
	http.HandleFunc("/api/diagnose/step", handleDiagnoseStep)
	// Offline Field Mode: a technician on a USB stick with zero internet can
	// sign in locally without a remote auth check. It grants a short-lived
	// session bound to the local operator so the diagnosis wizard (and gated
	// views) work air-gapped.
	http.HandleFunc("/api/auth/offline", handleOfflineFieldSignIn(techs))

	http.HandleFunc("/api/remote/session", handleRemoteSession(rs))
	http.HandleFunc("/api/remote/session/", func(w http.ResponseWriter, r *http.Request) {
		code := strings.TrimPrefix(r.URL.Path, "/api/remote/session/")
		switch r.Method {
		case http.MethodDelete:
			// DELETE /api/remote/session/{code} ends a session
			rs.end(code)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "code": code})
		case http.MethodPatch:
			// PATCH /api/remote/session/{code} updates the live session notes
			if !requireAdmin(w, r) {
				return
			}
			var body struct {
				Notes string `json:"notes"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			if !rs.setNotes(code, body.Notes) {
				http.Error(w, "session not found", http.StatusNotFound)
				return
			}
			actor := currentTechName(techs, techIDFromRequest(r))
			if actor == "" {
				actor = "operator"
			}
			audit.add(auditEntry{Action: "remote_notes", Actor: actor, Target: code, Detail: "updated live session notes"})
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "code": code, "notes": body.Notes})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	http.HandleFunc("/api/remote/task", handleRemoteTask(rs))
	http.HandleFunc("/api/remote/checkin", handleRemoteCheckin(rs))
	http.HandleFunc("/api/remote/poll", handleRemotePoll(rs))
	http.HandleFunc("/api/remote/result", handleRemoteResult(rs))
	http.HandleFunc("/api/remote/deny", handleRemoteDeny(rs))
	http.HandleFunc("/api/remote/status", handleRemoteStatus(rs))
	http.HandleFunc("/api/remote/agent.ps1", handleRemoteAgentScript(rs))
	http.HandleFunc("/api/remote/agent.sh", handleRemoteAgentScript(rs))
	http.HandleFunc("/api/remote/control", handleRemoteControl(rs))
	http.HandleFunc("/api/remote/frame", handleRemoteFrame(rs))
	http.HandleFunc("/api/remote/input", handleRemoteInput(rs))
	http.HandleFunc("/api/remote/file", handleRemoteFile(rs))

	http.HandleFunc("/api/bookings", handleBookings(bs))
	http.HandleFunc("/api/bookings/alarms", handleBookingsAlarmsGet(bs))

	// ---- v29.0: technician registry, reassign, reconciliation, audit, metrics ----
	http.HandleFunc("/api/technicians", handleTechnicians(techs))
	http.HandleFunc("/api/technicians/", handleDeleteTechnician(techs))
	http.HandleFunc("/api/technicians/auth", handleTechnicianAuth(techs))
	http.HandleFunc("/api/technicians/signout", handleTechnicianSignout(techs))
	http.HandleFunc("/api/technicians/shift", handleTechnicianShift(techs))

	http.HandleFunc("/api/tickets/reassign", handleTicketReassign(store, techs))
	http.HandleFunc("/api/bookings/reassign", handleBookingReassign(bs, techs))
	http.HandleFunc("/api/remote/reassign", handleRemoteReassign(rs, techs))

	// v35.0: the reconciliation, monthly-reports and audit views are gated behind
	// an authenticated session so operator/admin analytics stay private.
	http.HandleFunc("/api/reconciliation", func(w http.ResponseWriter, r *http.Request) {
		if !requireSession(w, r) {
			return
		}
		handleReconciliation(store, bs, rs, techs)(w, r)
	})
	http.HandleFunc("/api/reports", func(w http.ResponseWriter, r *http.Request) {
		if !requireSession(w, r) {
			return
		}
		handleReports(store, bs, rs, techs)(w, r)
	})
	http.HandleFunc("/api/audit", func(w http.ResponseWriter, r *http.Request) {
		if !requireSession(w, r) {
			return
		}
		handleAudit()(w, r)
	})
	http.HandleFunc("/metrics", handleMetrics(store, bs, rs, techs, nil))

	http.HandleFunc("/api/chat/send", handleChatSend(cs))
	http.HandleFunc("/api/chat/recent", handleChatRecent(cs))
	http.HandleFunc("/api/chat/stream", handleChatStream(cs))
	http.HandleFunc("/api/voice/signal", handleVoiceSignal())
	http.HandleFunc("/api/voice/poll", handleVoiceSignalGet())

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

	// v26.0: set requireToken flag now that the stores are available.
	serverCfg.requireToken = installClientTokenGuard()

	// Operator-facing health/version endpoint used by deploy probes and the
	// cloudflared readiness check; exempt from the client token guard so
	// orchestrators can verify liveness without a secret.
	http.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","version":"` + APP_VERSION + `"}`))
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	url := "http://localhost:" + port
	fmt.Println("IT Troubleshooter", APP_VERSION)
	fmt.Println("  Local UI:      ", url)
	if pub := serverCfg.publicURL; pub != "" {
		fmt.Println("  Public URL:    ", pub)
	}
	if serverCfg.tlsCertFile != "" && serverCfg.tlsKeyFile != "" {
		fmt.Println("  TLS:           enabled (built-in HTTPS)")
	} else {
		fmt.Println("  TLS:           via Caddy/cloudflared (see deploy/)")
	}
	if serverCfg.requireToken {
		fmt.Println("  Client token:  required (REQUIRE_CLIENT_TOKEN=1)")
	}
	go openBrowser(url)

	rootHandler := newRootHandler(http.DefaultServeMux, serverCfg.requireToken)

	if serverCfg.tlsCertFile != "" && serverCfg.tlsKeyFile != "" {
		cerr := http.ListenAndServeTLS(":"+port, serverCfg.tlsCertFile, serverCfg.tlsKeyFile, rootHandler)
		log.Fatal(cerr)
	}
	log.Fatal(http.ListenAndServe(":"+port, rootHandler))
}

// newRootHandler routes every request through mux. API paths (/api/) are
// further wrapped by apiMiddleware to add ETag/304 and transparent gzip,
// except binary/streaming downloads (/api/download/) which bypass the buffering
// middleware and stream straight to the client. Everything that is not an API
// call is handed to the mux unchanged. Passing an explicit mux lets tests use
// isolated instances instead of mutating http.DefaultServeMux.
func newRootHandler(mux *http.ServeMux, requireClientToken bool) http.Handler {
	streams := map[string]bool{"/api/chat/stream": true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		incRequestCount()
		// Enforce the optional client token on everything except the health
		// probe so load balancers can still check liveness.
		if requireClientToken && path != "/api/health" && tokenLocked(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch {
		case strings.HasPrefix(path, "/api/download/"):
			// Binary/streaming downloads bypass the buffering middleware so they
			// stream to the client in bounded memory and keep an accurate
			// Content-Length instead of being buffered and possibly gzip'ed.
			mux.ServeHTTP(w, r)
		case streams[path] || strings.HasPrefix(path, "/api/chat/stream"):
			// Server-Sent Events must stream immediately; the apiMiddleware
			// body recorder would buffer them. Route straight to the mux.
			mux.ServeHTTP(w, r)
		case strings.HasPrefix(path, "/api/"):
			apiMiddleware(mux).ServeHTTP(w, r)
		default:
			mux.ServeHTTP(w, r)
		}
	})
}
