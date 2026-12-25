package web

import (
	"errors"
	"fmt"
	"html/template"
	"strings"
)

// qrSpec describes a QR code version at Error Correction Level M (byte mode).
type qrSpec struct {
	version    int
	totalCode  int // total codewords (data + ecc)
	ecPerBlock int
	group1Cnt  int
	group1Data int
	group2Cnt  int
	group2Data int
	alignPos   []int
}

// Standard ISO/IEC 18004 Table 9 specs for Versions 1–10, ECC Level M.
var qrSpecsM = [...]qrSpec{
	{version: 1, totalCode: 26, ecPerBlock: 10, group1Cnt: 1, group1Data: 16},
	{version: 2, totalCode: 44, ecPerBlock: 16, group1Cnt: 1, group1Data: 28, alignPos: []int{6, 18}},
	{version: 3, totalCode: 70, ecPerBlock: 26, group1Cnt: 1, group1Data: 44, alignPos: []int{6, 22}},
	{version: 4, totalCode: 100, ecPerBlock: 18, group1Cnt: 2, group1Data: 32, alignPos: []int{6, 26}},
	{version: 5, totalCode: 134, ecPerBlock: 24, group1Cnt: 2, group1Data: 43, alignPos: []int{6, 30}},
	{version: 6, totalCode: 172, ecPerBlock: 16, group1Cnt: 4, group1Data: 27, alignPos: []int{6, 34}},
	{version: 7, totalCode: 196, ecPerBlock: 18, group1Cnt: 4, group1Data: 31, alignPos: []int{6, 22, 38}},
	{version: 8, totalCode: 242, ecPerBlock: 22, group1Cnt: 2, group1Data: 38, group2Cnt: 2, group2Data: 39, alignPos: []int{6, 24, 42}},
	{version: 9, totalCode: 292, ecPerBlock: 22, group1Cnt: 3, group1Data: 36, group2Cnt: 2, group2Data: 37, alignPos: []int{6, 26, 46}},
	{version: 10, totalCode: 346, ecPerBlock: 26, group1Cnt: 4, group1Data: 43, group2Cnt: 1, group2Data: 44, alignPos: []int{6, 28, 50}},
}

// RenderQRSVG encodes data as a QR code (Byte mode, ECC Level M, Versions 1–10)
// and renders a crisp inline SVG with zero scripts and a 4-module quiet zone.
func RenderQRSVG(data string) (template.HTML, error) {
	matrix, err := encodeQRMatrix([]byte(data))
	if err != nil {
		return "", err
	}
	n := len(matrix)
	const quiet = 4
	vb := n + 2*quiet
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="216" height="216" role="img" aria-label="TOTP setup QR code" shape-rendering="crispEdges">`, vb, vb)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#ffffff"/>`, vb, vb)
	b.WriteString(`<path fill="#1D1B18" d="`)
	for y := range n {
		x := 0
		for x < n {
			if !matrix[y][x] {
				x++
				continue
			}
			run := 1
			for x+run < n && matrix[y][x+run] {
				run++
			}
			fmt.Fprintf(&b, "M%d %dh%dv1h-%dz", x+quiet, y+quiet, run, run)
			x += run
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String()), nil
}

func encodeQRMatrix(payload []byte) ([][]bool, error) {
	spec, err := selectQRSpec(len(payload))
	if err != nil {
		return nil, err
	}
	dataBytes := buildQRDataCodewords(payload, spec)
	allCodewords := interleaveQRBlocks(dataBytes, spec)

	size := 17 + 4*spec.version
	modules := make([][]bool, size)
	isFunc := make([][]bool, size)
	for y := range size {
		modules[y] = make([]bool, size)
		isFunc[y] = make([]bool, size)
	}

	drawFunctionPatterns(modules, isFunc, spec)
	drawCodewords(modules, isFunc, allCodewords)

	// Evaluate all 8 mask patterns and pick the lowest penalty score.
	bestPenalty := -1
	bestModules := make([][]bool, size)
	for y := range size {
		bestModules[y] = make([]bool, size)
	}
	for mask := range 8 {
		cand := cloneMatrix(modules)
		applyMask(cand, isFunc, mask)
		drawFormatBits(cand, isFunc, mask)
		if spec.version >= 7 {
			drawVersionBits(cand, isFunc, spec.version)
		}
		p := qrPenalty(cand)
		if bestPenalty < 0 || p < bestPenalty {
			bestPenalty = p
			for y := range size {
				copy(bestModules[y], cand[y])
			}
		}
	}
	return bestModules, nil
}

func selectQRSpec(dataLen int) (qrSpec, error) {
	for _, spec := range qrSpecsM {
		dataCapBytes := spec.group1Cnt*spec.group1Data + spec.group2Cnt*spec.group2Data
		lenBits := 8
		if spec.version >= 10 {
			lenBits = 16
		}
		// 4-bit mode indicator + lenBits + 8*dataLen
		if 4+lenBits+8*dataLen <= 8*dataCapBytes {
			return spec, nil
		}
	}
	return qrSpec{}, errors.New("QR payload exceeds version 10-M capacity")
}

type bitBuffer struct {
	bits []bool
}

func (bb *bitBuffer) appendBits(val uint32, length int) {
	for i := length - 1; i >= 0; i-- {
		bb.bits = append(bb.bits, (val>>i)&1 == 1)
	}
}

func buildQRDataCodewords(payload []byte, spec qrSpec) []byte {
	dataCapBytes := spec.group1Cnt*spec.group1Data + spec.group2Cnt*spec.group2Data
	var bb bitBuffer
	bb.appendBits(0b0100, 4) // Byte mode
	lenBits := 8
	if spec.version >= 10 {
		lenBits = 16
	}
	bb.appendBits(uint32(len(payload)), lenBits)
	for _, b := range payload {
		bb.appendBits(uint32(b), 8)
	}
	// Terminator (up to 4 zero bits)
	capBits := dataCapBytes * 8
	term := min(4, capBits-len(bb.bits))
	bb.appendBits(0, term)
	// Pad to byte boundary
	if rem := len(bb.bits) % 8; rem != 0 {
		bb.appendBits(0, 8-rem)
	}
	// Pad codewords 0xEC, 0x11
	pad := [2]uint32{0xEC, 0x11}
	for i := 0; len(bb.bits) < capBits; i++ {
		bb.appendBits(pad[i%2], 8)
	}
	out := make([]byte, dataCapBytes)
	for i, bit := range bb.bits {
		if bit {
			out[i/8] |= 1 << (7 - i%8)
		}
	}
	return out
}

func interleaveQRBlocks(data []byte, spec qrSpec) []byte {
	numBlocks := spec.group1Cnt + spec.group2Cnt
	dataBlocks := make([][]byte, numBlocks)
	eccBlocks := make([][]byte, numBlocks)
	gen := rsGenerator(spec.ecPerBlock)
	offset := 0
	maxDataLen := 0
	for i := range numBlocks {
		n := spec.group1Data
		if i >= spec.group1Cnt {
			n = spec.group2Data
		}
		block := data[offset : offset+n]
		offset += n
		dataBlocks[i] = block
		eccBlocks[i] = rsRemainder(block, gen)
		if n > maxDataLen {
			maxDataLen = n
		}
	}
	out := make([]byte, 0, spec.totalCode)
	for i := range maxDataLen {
		for _, blk := range dataBlocks {
			if i < len(blk) {
				out = append(out, blk[i])
			}
		}
	}
	for i := range spec.ecPerBlock {
		for _, blk := range eccBlocks {
			out = append(out, blk[i])
		}
	}
	return out
}

// GF(256) multiplication modulo primitive polynomial 0x11D.
func gfMul(x, y byte) byte {
	var z int
	for i := 7; i >= 0; i-- {
		z = (z << 1) ^ ((z >> 7) * 0x11D)
		z ^= int((y>>i)&1) * int(x)
	}
	return byte(z)
}

func rsGenerator(degree int) []byte {
	res := make([]byte, degree)
	res[degree-1] = 1
	root := byte(1)
	for range degree {
		for j := range degree {
			res[j] = gfMul(res[j], root)
			if j+1 < degree {
				res[j] ^= res[j+1]
			}
		}
		root = gfMul(root, 0x02)
	}
	return res
}

func rsRemainder(data, gen []byte) []byte {
	rem := make([]byte, len(gen))
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[len(rem)-1] = 0
		for j, coef := range gen {
			rem[j] ^= gfMul(coef, factor)
		}
	}
	return rem
}

func setFunc(modules, isFunc [][]bool, x, y int, dark bool) {
	modules[y][x] = dark
	isFunc[y][x] = true
}

func drawFunctionPatterns(modules, isFunc [][]bool, spec qrSpec) {
	size := len(modules)
	// Timing patterns
	for i := range size {
		setFunc(modules, isFunc, 6, i, i%2 == 0)
		setFunc(modules, isFunc, i, 6, i%2 == 0)
	}
	// Finder patterns + separators
	drawFinder := func(cx, cy int) {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := cx+dx, cy+dy
				if x < 0 || x >= size || y < 0 || y >= size {
					continue
				}
				dist := max(absInt(dx), absInt(dy))
				setFunc(modules, isFunc, x, y, dist != 2 && dist != 4)
			}
		}
	}
	drawFinder(3, 3)
	drawFinder(size-4, 3)
	drawFinder(3, size-4)

	// Alignment patterns
	nAlign := len(spec.alignPos)
	for i, cy := range spec.alignPos {
		for j, cx := range spec.alignPos {
			if (i == 0 && j == 0) || (i == 0 && j == nAlign-1) || (i == nAlign-1 && j == 0) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					dist := max(absInt(dx), absInt(dy))
					setFunc(modules, isFunc, cx+dx, cy+dy, dist != 1)
				}
			}
		}
	}

	// Reserve format info strips (filled later with actual mask).
	for i := 0; i <= 5; i++ {
		setFunc(modules, isFunc, 8, i, false)
	}
	setFunc(modules, isFunc, 8, 7, false)
	setFunc(modules, isFunc, 8, 8, false)
	setFunc(modules, isFunc, 7, 8, false)
	for i := 9; i < 15; i++ {
		setFunc(modules, isFunc, 14-i, 8, false)
	}
	for i := 0; i < 8; i++ {
		setFunc(modules, isFunc, size-1-i, 8, false)
	}
	for i := 8; i < 15; i++ {
		setFunc(modules, isFunc, 8, size-15+i, false)
	}
	// Dark module
	setFunc(modules, isFunc, 8, size-8, true)

	// Reserve version info blocks for versions >= 7.
	if spec.version >= 7 {
		for i := range 18 {
			a := size - 11 + i%3
			b := i / 3
			setFunc(modules, isFunc, a, b, false)
			setFunc(modules, isFunc, b, a, false)
		}
	}
}

func drawFormatBits(modules, isFunc [][]bool, mask int) {
	// ECC Level M format indicator bits = 00.
	data := mask
	rem := data
	for range 10 {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	fbits := ((data << 10) | rem) ^ 0x5412
	size := len(modules)
	bit := func(i int) bool { return (fbits>>i)&1 == 1 }

	for i := 0; i <= 5; i++ {
		setFunc(modules, isFunc, 8, i, bit(i))
	}
	setFunc(modules, isFunc, 8, 7, bit(6))
	setFunc(modules, isFunc, 8, 8, bit(7))
	setFunc(modules, isFunc, 7, 8, bit(8))
	for i := 9; i < 15; i++ {
		setFunc(modules, isFunc, 14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		setFunc(modules, isFunc, size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		setFunc(modules, isFunc, 8, size-15+i, bit(i))
	}
	setFunc(modules, isFunc, 8, size-8, true)
}

func drawVersionBits(modules, isFunc [][]bool, version int) {
	rem := version
	for range 12 {
		rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
	}
	vbits := (version << 12) | rem
	size := len(modules)
	for i := range 18 {
		d := (vbits>>i)&1 == 1
		a := size - 11 + i%3
		b := i / 3
		setFunc(modules, isFunc, a, b, d)
		setFunc(modules, isFunc, b, a, d)
	}
}

func drawCodewords(modules, isFunc [][]bool, data []byte) {
	size := len(modules)
	bitIdx := 0
	totalBits := len(data) * 8
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := range size {
			for j := range 2 {
				x := right - j
				upward := ((right + 1) & 2) == 0
				y := vert
				if upward {
					y = size - 1 - vert
				}
				if !isFunc[y][x] && bitIdx < totalBits {
					modules[y][x] = (data[bitIdx>>3]>>(7-(bitIdx&7)))&1 == 1
					bitIdx++
				}
			}
		}
	}
}

func applyMask(modules, isFunc [][]bool, mask int) {
	size := len(modules)
	for y := range size {
		for x := range size {
			if isFunc[y][x] {
				continue
			}
			var inv bool
			switch mask {
			case 0:
				inv = (x+y)%2 == 0
			case 1:
				inv = y%2 == 0
			case 2:
				inv = x%3 == 0
			case 3:
				inv = (x+y)%3 == 0
			case 4:
				inv = (x/3+y/2)%2 == 0
			case 5:
				inv = ((x*y)%2 + (x*y)%3) == 0
			case 6:
				inv = ((x*y)%2+(x*y)%3)%2 == 0
			case 7:
				inv = ((x+y)%2+(x*y)%3)%2 == 0
			}
			if inv {
				modules[y][x] = !modules[y][x]
			}
		}
	}
}

func qrPenalty(m [][]bool) int {
	size := len(m)
	penalty := 0
	darkCount := 0

	// Rule 1: adjacent modules in row/col in same color.
	for y := range size {
		runColor := false
		runLen := 0
		for x := range size {
			if m[y][x] {
				darkCount++
			}
			if x == 0 || m[y][x] != runColor {
				runColor = m[y][x]
				runLen = 1
			} else {
				runLen++
				if runLen == 5 {
					penalty += 3
				} else if runLen > 5 {
					penalty++
				}
			}
		}
	}
	for x := range size {
		runColor := false
		runLen := 0
		for y := range size {
			if y == 0 || m[y][x] != runColor {
				runColor = m[y][x]
				runLen = 1
			} else {
				runLen++
				if runLen == 5 {
					penalty += 3
				} else if runLen > 5 {
					penalty++
				}
			}
		}
	}

	// Rule 2: 2x2 blocks of same color.
	for y := range size - 1 {
		for x := range size - 1 {
			c := m[y][x]
			if c == m[y][x+1] && c == m[y+1][x] && c == m[y+1][x+1] {
				penalty += 3
			}
		}
	}

	// Rule 3: finder-like 1:1:3:1:1 patterns preceded or followed by 4 light modules.
	for y := range size {
		var bits11 uint16
		for x := range size {
			bits11 = (bits11 << 1) & 0x7FF
			if m[y][x] {
				bits11 |= 1
			}
			if x >= 10 && (bits11 == 0b10111010000 || bits11 == 0b00001011101) {
				penalty += 40
			}
		}
	}
	for x := range size {
		var bits11 uint16
		for y := range size {
			bits11 = (bits11 << 1) & 0x7FF
			if m[y][x] {
				bits11 |= 1
			}
			if y >= 10 && (bits11 == 0b10111010000 || bits11 == 0b00001011101) {
				penalty += 40
			}
		}
	}

	// Rule 4: balance of dark vs light modules.
	total := size * size
	k := absInt(darkCount*20 - total*10)
	penalty += (k / total) * 10
	return penalty
}

func cloneMatrix(src [][]bool) [][]bool {
	dst := make([][]bool, len(src))
	for y, row := range src {
		dst[y] = make([]bool, len(row))
		copy(dst[y], row)
	}
	return dst
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
