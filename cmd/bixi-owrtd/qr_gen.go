package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
)

// Pure-Go ISO/IEC 18004 QR Code encoder (Byte mode, ECC Level M, Versions 1..8)
// producing crisp monochrome PNG base64 for Wi-Fi hotspot quick-connect QR dialogs.

type qrBlockSpec struct {
	count int
	data  int
	ec    int
}

type qrVersionSpec struct {
	ver     int
	size    int
	maxByte int
	align   []int
	blocks  []qrBlockSpec
	verBits uint32 // 18-bit version info for V >= 7
}

var qrVersionsM = []qrVersionSpec{
	{1, 21, 14, nil, []qrBlockSpec{{1, 16, 10}}, 0},
	{2, 25, 26, []int{6, 18}, []qrBlockSpec{{1, 28, 16}}, 0},
	{3, 29, 42, []int{6, 22}, []qrBlockSpec{{1, 44, 26}}, 0},
	{4, 33, 62, []int{6, 26}, []qrBlockSpec{{2, 32, 18}}, 0},
	{5, 37, 84, []int{6, 30}, []qrBlockSpec{{2, 43, 24}}, 0},
	{6, 41, 106, []int{6, 34}, []qrBlockSpec{{4, 27, 16}}, 0},
	{7, 45, 122, []int{6, 22, 38}, []qrBlockSpec{{4, 31, 18}}, 0x07c94},
	{8, 49, 152, []int{6, 24, 42}, []qrBlockSpec{{2, 38, 22}, {2, 39, 22}}, 0x085bc},
}

// 15-bit format info for ECC level M (00) + mask 0..7, BCH(15,5) XOR 0x5412.
var qrFormatBitsM = [8]uint16{
	0x5412, 0x5125, 0x5e7c, 0x5b4b,
	0x45f9, 0x40ce, 0x4f97, 0x4aa0,
}

func gfMul(a, b byte) byte {
	var p byte
	for i := 0; i < 8; i++ {
		if (b & 1) != 0 {
			p ^= a
		}
		hi := (a & 0x80) != 0
		a <<= 1
		if hi {
			a ^= 0x1d // x^8 + x^4 + x^3 + x^2 + 1 (0x11d)
		}
		b >>= 1
	}
	return p
}

func qrRSGenerator(ecLen int) []byte {
	gen := []byte{1}
	root := byte(1)
	for i := 0; i < ecLen; i++ {
		next := make([]byte, len(gen)+1)
		for j, g := range gen {
			next[j] ^= g
			next[j+1] ^= gfMul(g, root)
		}
		gen = next
		root = gfMul(root, 2)
	}
	return gen
}

func qrRSRemainder(data []byte, ecLen int) []byte {
	gen := qrRSGenerator(ecLen)
	rem := make([]byte, ecLen)
	for _, d := range data {
		factor := d ^ rem[0]
		copy(rem, rem[1:])
		rem[ecLen-1] = 0
		for i := 0; i < ecLen; i++ {
			rem[i] ^= gfMul(gen[i+1], factor)
		}
	}
	return rem
}

type qrBitBuf struct {
	bits []byte
}

func (b *qrBitBuf) put(val uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if (val>>uint(i))&1 != 0 {
			b.bits = append(b.bits, 1)
		} else {
			b.bits = append(b.bits, 0)
		}
	}
}

func encodeQRMatrix(payload string) ([][]bool, error) {
	raw := []byte(payload)
	var spec *qrVersionSpec
	for i := range qrVersionsM {
		if len(raw) <= qrVersionsM[i].maxByte {
			spec = &qrVersionsM[i]
			break
		}
	}
	if spec == nil {
		return nil, errors.New("QR payload too long")
	}

	totalData := 0
	for _, blk := range spec.blocks {
		totalData += blk.count * blk.data
	}

	var bb qrBitBuf
	bb.put(0x4, 4) // Byte mode indicator
	bb.put(uint32(len(raw)), 8)
	for _, c := range raw {
		bb.put(uint32(c), 8)
	}
	// Terminator (up to 4 zero bits)
	capBits := totalData * 8
	term := 4
	if capBits-len(bb.bits) < term {
		term = capBits - len(bb.bits)
	}
	bb.put(0, term)
	for len(bb.bits)%8 != 0 {
		bb.put(0, 1)
	}
	dataCW := make([]byte, 0, totalData)
	for i := 0; i < len(bb.bits); i += 8 {
		var v byte
		for j := 0; j < 8; j++ {
			v = (v << 1) | bb.bits[i+j]
		}
		dataCW = append(dataCW, v)
	}
	padBytes := [2]byte{0xec, 0x11}
	for pi := 0; len(dataCW) < totalData; pi++ {
		dataCW = append(dataCW, padBytes[pi&1])
	}

	// Split into RS blocks & interleave
	var dataBlocks [][]byte
	var ecBlocks [][]byte
	off := 0
	maxDataLen := 0
	ecLen := 0
	for _, blk := range spec.blocks {
		ecLen = blk.ec
		if blk.data > maxDataLen {
			maxDataLen = blk.data
		}
		for i := 0; i < blk.count; i++ {
			d := append([]byte(nil), dataCW[off:off+blk.data]...)
			off += blk.data
			dataBlocks = append(dataBlocks, d)
			ecBlocks = append(ecBlocks, qrRSRemainder(d, blk.ec))
		}
	}
	finalCW := make([]byte, 0, totalData+len(ecBlocks)*ecLen)
	for i := 0; i < maxDataLen; i++ {
		for _, d := range dataBlocks {
			if i < len(d) {
				finalCW = append(finalCW, d[i])
			}
		}
	}
	for i := 0; i < ecLen; i++ {
		for _, e := range ecBlocks {
			finalCW = append(finalCW, e[i])
		}
	}

	n := spec.size
	mod := make([][]bool, n)
	fn := make([][]bool, n)
	for y := 0; y < n; y++ {
		mod[y] = make([]bool, n)
		fn[y] = make([]bool, n)
	}
	setFn := func(x, y int, dark bool) {
		if x >= 0 && y >= 0 && x < n && y < n {
			mod[y][x] = dark
			fn[y][x] = true
		}
	}

	// Finder patterns + separators
	drawFinder := func(cx, cy int) {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				adx, ady := dx, dy
				if adx < 0 {
					adx = -adx
				}
				if ady < 0 {
					ady = -ady
				}
				dist := adx
				if ady > dist {
					dist = ady
				}
				dark := dist != 2 && dist != 4
				setFn(cx+dx, cy+dy, dark)
			}
		}
	}
	drawFinder(3, 3)
	drawFinder(n-4, 3)
	drawFinder(3, n-4)

	// Alignment patterns
	for i, cy := range spec.align {
		for j, cx := range spec.align {
			if (i == 0 && j == 0) || (i == 0 && j == len(spec.align)-1) || (i == len(spec.align)-1 && j == 0) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					adx, ady := dx, dy
					if adx < 0 {
						adx = -adx
					}
					if ady < 0 {
						ady = -ady
					}
					dist := adx
					if ady > dist {
						dist = ady
					}
					setFn(cx+dx, cy+dy, dist != 1)
				}
			}
		}
	}

	// Timing patterns
	for i := 8; i < n-8; i++ {
		if !fn[6][i] {
			setFn(i, 6, i%2 == 0)
		}
		if !fn[i][6] {
			setFn(6, i, i%2 == 0)
		}
	}

	// Dark module + reserve format areas
	setFn(8, n-8, true)
	for i := 0; i <= 8; i++ {
		if !fn[8][i] {
			fn[8][i] = true
		}
		if !fn[i][8] {
			fn[i][8] = true
		}
	}
	for i := 0; i < 8; i++ {
		fn[8][n-1-i] = true
		fn[n-1-i][8] = true
	}

	// Version info for V >= 7
	if spec.ver >= 7 {
		vb := spec.verBits
		for i := 0; i < 18; i++ {
			dark := ((vb >> uint(i)) & 1) != 0
			a := n - 11 + i%3
			b := i / 3
			setFn(a, b, dark)
			setFn(b, a, dark)
		}
	}

	// Place data codewords in 2-column zigzag
	bitIdx := 0
	totalBits := len(finalCW) * 8
	up := true
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for step := 0; step < n; step++ {
			y := step
			if up {
				y = n - 1 - step
			}
			for dx := 0; dx < 2; dx++ {
				x := right - dx
				if fn[y][x] {
					continue
				}
				dark := false
				if bitIdx < totalBits {
					dark = ((finalCW[bitIdx>>3] >> uint(7-(bitIdx&7))) & 1) != 0
					bitIdx++
				}
				mod[y][x] = dark
			}
		}
		up = !up
	}

	applyFormat := func(m [][]bool, mask int) {
		bits := qrFormatBitsM[mask]
		// Copy 1 around top-left
		for i := 0; i <= 5; i++ {
			m[8][i] = ((bits >> uint(14-i)) & 1) != 0
		}
		m[8][7] = ((bits >> 8) & 1) != 0
		m[8][8] = ((bits >> 7) & 1) != 0
		m[7][8] = ((bits >> 6) & 1) != 0
		for i := 0; i <= 5; i++ {
			m[5-i][8] = ((bits >> uint(5-i)) & 1) != 0
		}
		// Copy 2 bottom-left & top-right
		for i := 0; i <= 6; i++ {
			m[n-1-i][8] = ((bits >> uint(14-i)) & 1) != 0
		}
		for i := 0; i <= 7; i++ {
			m[8][n-8+i] = ((bits >> uint(7-i)) & 1) != 0
		}
	}

	maskPred := func(mask, x, y int) bool {
		switch mask {
		case 0:
			return (x+y)%2 == 0
		case 1:
			return y%2 == 0
		case 2:
			return x%3 == 0
		case 3:
			return (x+y)%3 == 0
		case 4:
			return (y/2+x/3)%2 == 0
		case 5:
			return (x*y)%2+(x*y)%3 == 0
		case 6:
			return ((x*y)%2+(x*y)%3)%2 == 0
		default:
			return ((x+y)%2+(x*y)%3)%2 == 0
		}
	}

	// Pick lowest penalty mask
	bestScore := 1 << 30
	var best [][]bool
	for mask := 0; mask < 8; mask++ {
		cand := make([][]bool, n)
		darkCnt := 0
		for y := 0; y < n; y++ {
			cand[y] = make([]bool, n)
			for x := 0; x < n; x++ {
				v := mod[y][x]
				if !fn[y][x] && maskPred(mask, x, y) {
					v = !v
				}
				cand[y][x] = v
			}
		}
		applyFormat(cand, mask)
		score := 0
		// Penalty 1: adjacent same-color runs
		for y := 0; y < n; y++ {
			runH, runV := 1, 1
			for x := 1; x < n; x++ {
				if cand[y][x] == cand[y][x-1] {
					runH++
				} else {
					if runH >= 5 {
						score += 3 + (runH - 5)
					}
					runH = 1
				}
				if cand[x][y] == cand[x-1][y] {
					runV++
				} else {
					if runV >= 5 {
						score += 3 + (runV - 5)
					}
					runV = 1
				}
			}
			if runH >= 5 {
				score += 3 + (runH - 5)
			}
			if runV >= 5 {
				score += 3 + (runV - 5)
			}
		}
		// Penalty 2: 2x2 blocks
		for y := 0; y < n-1; y++ {
			for x := 0; x < n-1; x++ {
				v := cand[y][x]
				if v == cand[y][x+1] && v == cand[y+1][x] && v == cand[y+1][x+1] {
					score += 3
				}
			}
		}
		// Penalty 4: dark ratio balance
		for y := 0; y < n; y++ {
			for x := 0; x < n; x++ {
				if cand[y][x] {
					darkCnt++
				}
			}
		}
		pct := darkCnt * 100 / (n * n)
		diff := pct - 50
		if diff < 0 {
			diff = -diff
		}
		score += (diff / 5) * 10
		if score < bestScore {
			bestScore = score
			best = cand
		}
	}
	return best, nil
}

// encodeQRPNGBase64 renders a QR code with a 4-module quiet zone to a base64 PNG.
func encodeQRPNGBase64(payload string, scale int) (string, error) {
	if scale < 2 {
		scale = 6
	}
	mat, err := encodeQRMatrix(payload)
	if err != nil {
		return "", err
	}
	const quiet = 4
	n := len(mat)
	imgSize := (n + quiet*2) * scale
	img := image.NewPaletted(image.Rect(0, 0, imgSize, imgSize), color.Palette{color.White, color.Black})
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if !mat[y][x] {
				continue
			}
			px := (x + quiet) * scale
			py := (y + quiet) * scale
			for dy := 0; dy < scale; dy++ {
				for dx := 0; dx < scale; dx++ {
					img.SetColorIndex(px+dx, py+dy, 1)
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}
