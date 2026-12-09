package main

import "testing"

// qrDeinterleave + verify: reconstruct per-block data/ecc from a flat,
// interleaved codeword stream using the same layout qrInterleave produced.
func qrSplitBlocks(v qrVersionRow, stream []int) ([][]int, [][]int) {
	blockCount := v.blockCount
	shortN := v.shortBlocks
	blockLens := make([]int, blockCount)
	for b := 0; b < blockCount; b++ {
		if b < shortN {
			blockLens[b] = v.shortLen
		} else {
			blockLens[b] = v.regLen
		}
	}
	dataCap := v.dataTotal
	dataStream := stream[:dataCap]
	eccStream := stream[dataCap:]
	blocks := make([][]int, blockCount)
	pos := 0
	for col := 0; col < v.regLen; col++ {
		for b := 0; b < blockCount; b++ {
			if col < blockLens[b] {
				blocks[b] = append(blocks[b], dataStream[pos])
				pos++
			}
		}
	}
	eccs := make([][]int, blockCount)
	pos = 0
	for col := 0; col < v.ecPerBlock; col++ {
		for b := 0; b < blockCount; b++ {
			eccs[b] = append(eccs[b], eccStream[pos])
			pos++
		}
	}
	return blocks, eccs
}

// qrTryMask fully decodes a grid under the given mask; returns payload + ok.
func qrTryMask(g qrGrid, v qrVersionRow, mask int) (string, bool) {
	n := len(g)
	var bits []int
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
				raw := g[r][c]
				if qrMaskValue(mask, r, c) {
					raw = !raw
				}
				if raw {
					bits = append(bits, 1)
				} else {
					bits = append(bits, 0)
				}
			}
		}
		up = !up
	}
	totalCW := v.dataTotal + v.blockCount*v.ecPerBlock
	if len(bits) < totalCW*8 {
		return "", false
	}
	cw := make([]int, 0, totalCW)
	for i := 0; i < totalCW*8 && i+7 < len(bits); i += 8 {
		val := 0
		for k := 0; k < 8; k++ {
			val = val<<1 | bits[i+k]
		}
		cw = append(cw, val)
	}
	if len(cw) != totalCW {
		return "", false
	}
	blocks, eccs := qrSplitBlocks(v, cw)
	gen := rsGen(v.ecPerBlock)
	for i := range blocks {
		concat := append(append([]int{}, blocks[i]...), eccs[i]...)
		rem := rsRem(concat, gen)
		for _, z := range rem {
			if z != 0 {
				return "", false
			}
		}
	}
	// Rebuild the original flat data codewords and parse the byte-mode message.
	flat := make([]int, 0, v.dataTotal)
	for pass := 0; pass < 2; pass++ {
		// concatenate blocks in order to reconstruct original flat words
	}
	for b := 0; b < v.blockCount; b++ {
		flat = append(flat, blocks[b]...)
	}
	if len(flat) < 2 {
		return "", false
	}
	// mode = high 4 bits of byte0; count = next 8 bits; payload = count bytes.
	mode := flat[0] >> 4
	if mode != 4 {
		return "", false
	}
	// collect bits MSB-first from flat bytes to parse cross-byte fields.
	var msg []int
	for _, w := range flat {
		for k := 7; k >= 0; k-- {
			msg = append(msg, (w>>uint(k))&1)
		}
	}
	// skip 4-bit mode
	pos := 4
	count := 0
	for k := 0; k < 8; k++ {
		count = count<<1 | msg[pos]
		pos++
	}
	if count > v.dataTotal {
		return "", false
	}
	out := make([]byte, 0, count)
	for i := 0; i < count; i++ {
		w := 0
		for k := 0; k < 8; k++ {
			w = w<<1 | msg[pos]
			pos++
		}
		out = append(out, byte(w))
	}
	return string(out), true
}

// qrDecode decodes a grid by trying all 8 masks; the correct mask yields a
// valid RS remainder, so only the true symbol decodes.
func qrDecode(g qrGrid) (string, bool) {
	n := len(g)
	var v qrVersionRow
	found := false
	for _, row := range qrVersions {
		if row.size == n {
			v = row
			found = true
			break
		}
	}
	if !found {
		return "", false
	}
	for mask := 0; mask < 8; mask++ {
		if payload, ok := qrTryMask(g, v, mask); ok {
			return payload, true
		}
	}
	return "", false
}

func TestQREncodeRoundTrip(t *testing.T) {
	gfBuild()
	cases := []string{
		"http://127.0.0.1:8080/#/field-log/daily-check",
		"https://noc.example.int/net/#/field-log/we-cam-12",
		"http://localhost:8080/?triage=1",
		"PRINTER-22",
	}
	for i, c := range cases {
		g := qrEncode(c)
		got, ok := qrDecode(g)
		if !ok {
			t.Fatalf("case %d: symbol did not decode (payload %q, size %d)", i, c, len(g))
		}
		if got != c {
			t.Fatalf("case %d: decode mismatch: got %q want %q", i, got, c)
		}
	}
}
