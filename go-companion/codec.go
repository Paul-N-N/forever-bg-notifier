package main

// Signal-strip codec: mirrors ForeverBGNotifier/Core.lua's Encode().
// Row 0 = sync(16 blocks) + header(9 bytes):
//   version<<4|flags, cols>>8, cols, dataRows, len>>8, len, crc16>>8, crc16
// then header CRC8. Payload bits follow MSB-first, row-major.
// 1 is white, 0 black; the addon draws blocks at 4px nominal.

import (
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	version    = 1
	minCols    = 256
	maxCols    = 1200
	maxRows    = 32
	maxPayload = 512
	headerLen  = 8 // bytes before the header CRC
	blockSize  = 4
	cropWidth  = 8192
	cropHeight = 512
)

var syncPattern = [16]uint8{1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 1, 0, 0, 1, 1}

func crc16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func crc8(data []byte) uint8 {
	var crc uint8
	for _, b := range data {
		crc ^= b
		for i := 0; i < 8; i++ {
			if crc&0x80 != 0 {
				crc = (crc << 1) ^ 0x07
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func bitsOf(data []byte) []uint8 {
	bits := make([]uint8, 0, len(data)*8)
	for _, b := range data {
		for i := 7; i >= 0; i-- {
			bits = append(bits, (b>>uint(i))&1)
		}
	}
	return bits
}

func encodeRows(payload []byte, cols int) ([][]uint8, error) {
	if len(payload) > maxPayload {
		return nil, fmt.Errorf("payload too long")
	}
	if cols < minCols || cols > maxCols {
		return nil, fmt.Errorf("cols out of range")
	}
	dataRows := max(1, (len(payload)*8+cols-1)/cols)
	pc := crc16(payload)
	header := []byte{
		version << 4,
		byte(cols >> 8), byte(cols),
		byte(dataRows),
		byte(len(payload) >> 8), byte(len(payload)),
		byte(pc >> 8), byte(pc),
	}
	row0 := append([]uint8{}, syncPattern[:]...)
	row0 = append(row0, bitsOf(header)...)
	row0 = append(row0, bitsOf([]byte{crc8(header)})...)
	for len(row0) < cols {
		row0 = append(row0, 0)
	}
	data := bitsOf(payload)
	for len(data) < dataRows*cols {
		data = append(data, 0)
	}
	rows := [][]uint8{row0[:cols]}
	for r := 0; r < dataRows; r++ {
		rows = append(rows, data[r*cols:(r+1)*cols])
	}
	return rows, nil
}

// renderTGA renders rows as an uncompressed truecolor TGA (bottom-up),
// with one extra black block row/column of backing like the addon draws.
func renderTGA(rows [][]uint8, block int) []byte {
	widthBlocks := len(rows[0]) + 1
	heightBlocks := len(rows) + 1
	w := widthBlocks * block
	h := heightBlocks * block
	header := []byte{
		0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		byte(w), byte(w >> 8), byte(h), byte(h >> 8),
		24, 0,
	}
	out := append([]byte{}, header...)
	for y := h - 1; y >= 0; y-- {
		r := y / block
		var row []uint8
		if r < len(rows) {
			row = rows[r]
		}
		for x := 0; x < w; x++ {
			c := x / block
			if c < len(row) && row[c] == 1 {
				out = append(out, 0xFF, 0xFF, 0xFF)
			} else {
				out = append(out, 0, 0, 0)
			}
		}
	}
	return out
}

// GrayImage is a top-left grayscale crop with fast random access.
type GrayImage struct {
	Width  int
	Height int
	Stride int
	Data   []byte
}

func (g *GrayImage) Get(x, y int) int {
	if g == nil || g.Stride == 0 {
		return 0
	}
	if x < 0 || x >= g.Stride {
		return 0
	}
	idx := y*g.Stride + x
	if y < 0 || idx >= len(g.Data) {
		return 0
	}
	return int(g.Data[idx])
}

func cropGray(img image.Image) *GrayImage {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	cw := min(w, cropWidth)
	ch := min(h, cropHeight)
	data := make([]byte, cw*ch)
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			data[y*cw+x] = color.GrayModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.Gray).Y
		}
	}
	return &GrayImage{Width: w, Height: h, Stride: cw, Data: data}
}

func loadGray(path string) (*GrayImage, error) {
	if strings.EqualFold(filepath.Ext(path), ".tga") {
		raw, err := os.ReadFile(path)
		if err == nil {
			if g := decodeTGA(raw); g != nil {
				return g, nil
			}
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	return cropGray(img), nil
}

func decodeTGA(raw []byte) *GrayImage {
	if len(raw) < 18 {
		return nil
	}
	idLen := int(raw[0])
	cmapType := raw[1]
	imgType := raw[2]
	if cmapType != 0 || (imgType != 2 && imgType != 10) {
		return nil
	}
	width := int(raw[12]) | int(raw[13])<<8
	height := int(raw[14]) | int(raw[15])<<8
	depth := int(raw[16])
	descriptor := raw[17]
	if (depth != 24 && depth != 32) || width == 0 || height == 0 {
		return nil
	}
	bpp := depth / 8
	offset := 18 + idLen
	if offset > len(raw) {
		return nil
	}
	topOrigin := descriptor&0x20 != 0
	rightOrigin := descriptor&0x10 != 0
	cropW := min(width, cropWidth)
	cropH := min(height, cropHeight)
	data := make([]byte, cropW*cropH)
	grayAt := func(px []byte, i int) byte {
		b0, g0, r0 := px[i], px[i+1], px[i+2]
		return byte((299*int(r0) + 587*int(g0) + 114*int(b0)) / 1000)
	}
	put := func(idx int, gray byte) {
		x := idx % width
		storedRow := idx / width
		y := storedRow
		if !topOrigin {
			y = height - 1 - storedRow
		}
		if rightOrigin {
			x = width - 1 - x
		}
		if x >= 0 && x < cropW && y >= 0 && y < cropH {
			data[y*cropW+x] = gray
		}
	}
	if imgType == 2 {
		strideBytes := width * bpp
		for storedRow := 0; storedRow < height; storedRow++ {
			y := storedRow
			if !topOrigin {
				y = height - 1 - storedRow
			}
			if y >= cropH {
				continue
			}
			base := offset + storedRow*strideBytes
			for x := 0; x < cropW; x++ {
				sx := x
				if rightOrigin {
					sx = width - 1 - x
				}
				i := base + sx*bpp
				if i+bpp > len(raw) {
					break
				}
				data[y*cropW+x] = grayAt(raw, i)
			}
		}
	} else {
		pos := offset
		idx := 0
		total := width * height
		for idx < total && pos < len(raw) {
			packet := raw[pos]
			pos++
			count := int(packet&0x7F) + 1
			if packet&0x80 != 0 {
				if pos+bpp > len(raw) {
					break
				}
				g := grayAt(raw, pos)
				pos += bpp
				for i := 0; i < count; i++ {
					put(idx, g)
					idx++
				}
			} else {
				for i := 0; i < count && pos+bpp <= len(raw); i++ {
					put(idx, grayAt(raw, pos))
					pos += bpp
					idx++
				}
			}
		}
	}
	return &GrayImage{Width: width, Height: height, Stride: cropW, Data: data}
}

func syncScore(img *GrayImage, x0, y0 int, b float64) int {
	score := 0
	cy := int(float64(y0) + 0.5*b)
	for c, want := range syncPattern {
		cx := int(float64(x0) + (float64(c)+0.5)*b)
		if (img.Get(cx, cy) >= 128) == (want == 1) {
			score++
		}
	}
	return score
}

func medianFloats(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := append([]float64{}, vals...)
	sort.Float64s(s)
	m := len(s) / 2
	if len(s)%2 == 1 {
		return s[m]
	}
	return (s[m-1] + s[m]) / 2
}

func estimateBlock(img *GrayImage) float64 {
	var estimates []float64
	for y := 0; y < 4; y++ {
		var runs []float64
		prev := -1
		run := 0
		limit := min(img.Width, 512)
		for x := 0; x < limit; x++ {
			v := 0
			if img.Get(x, y) >= 128 {
				v = 1
			}
			if prev < 0 {
				prev, run = v, 1
			} else if v == prev {
				run++
			} else {
				runs = append(runs, float64(run))
				prev, run = v, 1
				if len(runs) >= 10 {
					break
				}
			}
		}
		var vals []float64
		if len(runs) > 3 {
			vals = runs[1:min(9, len(runs))]
		} else {
			vals = runs
		}
		if len(vals) > 0 {
			estimates = append(estimates, medianFloats(vals))
		}
	}
	if len(estimates) == 0 {
		return 0
	}
	return medianFloats(estimates)
}

func tryGrid(img *GrayImage, x0, y0 int, b float64) []byte {
	side := max(1, int(math.Round(b/2)))
	bitMean := func(r, c int) int {
		cx := float64(x0) + (float64(c)+0.5)*b
		cy := float64(y0) + (float64(r)+0.5)*b
		half := float64(side) / 2
		sx := int(cx - half + 0.5)
		sy := int(cy - half + 0.5)
		sum := 0
		for yy := sy; yy < sy+side; yy++ {
			for xx := sx; xx < sx+side; xx++ {
				sum += img.Get(xx, yy)
			}
		}
		if sum >= 128*side*side {
			return 1
		}
		return 0
	}
	for c, want := range syncPattern {
		cx := int(float64(x0) + (float64(c)+0.5)*b)
		cy := int(float64(y0) + 0.5*b)
		if (img.Get(cx, cy) >= 128) != (want == 1) {
			return nil
		}
	}
	readBytes := func(firstRow, start, n, cols int) []byte {
		out := make([]byte, n)
		for i := 0; i < n*8; i++ {
			pos := start + i
			v := bitMean(firstRow+pos/cols, pos%cols)
			out[i/8] |= byte(v) << uint(7-i%8)
		}
		return out
	}
	h := readBytes(0, len(syncPattern), headerLen+1, maxCols)
	if crc8(h[:headerLen]) != h[headerLen] || h[0]>>4 != version {
		return nil
	}
	cols := int(h[1])<<8 | int(h[2])
	rows := int(h[3])
	n := int(h[4])<<8 | int(h[5])
	if cols < minCols || cols > maxCols || rows < 1 || rows > maxRows {
		return nil
	}
	if n > maxPayload || n > rows*cols/8 {
		return nil
	}
	payload := readBytes(1, 0, n, cols)
	if crc16(payload) != uint16(h[6])<<8|uint16(h[7]) {
		return nil
	}
	return payload
}

// decodeRLE decodes by following each row's black/white runs, immune
// to cumulative pitch drift at fractional block sizes.
func decodeRLE(img *GrayImage, dx, dy int, b float64) []byte {
	rowBits := func(r, maxBlocks int) []uint8 {
		yLo := int(float64(dy) + float64(r)*b + 0.25*b)
		yHi := int(float64(dy) + float64(r+1)*b - 0.25*b)
		var ys []int
		if yHi <= yLo {
			ys = []int{int(float64(dy) + (float64(r)+0.5)*b)}
		} else {
			for yy := yLo; yy < yHi; yy++ {
				ys = append(ys, yy)
			}
		}
		valAt := func(xx int) int {
			sum := 0
			for _, yy := range ys {
				sum += img.Get(xx, yy)
			}
			if float64(sum)/float64(len(ys)) >= 128 {
				return 1
			}
			return 0
		}
		// Sample the row once, then walk its runs. Runs shorter than
		// 0.4 block are texture seams (1px dark columns at tile
		// boundaries on large renders), not blocks: rounding one to a
		// whole block shifts every following bit by one. Merge them
		// into the previous run (or the next, at row start).
		x0 := int(math.Round(float64(dx)))
		xLimit := min(img.Width, x0+int(float64(maxBlocks)*b*1.4)+int(4*b)+16)
		type run struct {
			v   int
			len int
		}
		var runs []run
		for x := x0; x < xLimit; x++ {
			v := valAt(x)
			if len(runs) > 0 && runs[len(runs)-1].v == v {
				runs[len(runs)-1].len++
			} else {
				runs = append(runs, run{v, 1})
			}
		}
		for i := 0; i < len(runs); {
			if float64(runs[i].len) < 0.4*b && len(runs) > 1 {
				if i > 0 {
					runs[i-1].len += runs[i].len
					runs = append(runs[:i], runs[i+1:]...)
				} else {
					runs[1].len += runs[0].len
					runs = runs[1:]
				}
				continue
			}
			i++
		}
		var bits []uint8
		for _, r := range runs {
			if len(bits) >= maxBlocks {
				break
			}
			k := max(1, int(math.Round(float64(r.len)/b)))
			for i := 0; i < k && len(bits) < maxBlocks; i++ {
				bits = append(bits, uint8(r.v))
			}
		}
		if len(bits) > maxBlocks {
			bits = bits[:maxBlocks]
		}
		return bits
	}
	bitsToBytes := func(bits []uint8) []byte {
		out := make([]byte, len(bits)/8)
		for i, v := range bits[:len(out)*8] {
			out[i/8] |= v << uint(7-i%8)
		}
		return out
	}
	row0 := rowBits(0, maxCols)
	if len(row0) < len(syncPattern)+(headerLen+1)*8 {
		return nil
	}
	for i, want := range syncPattern {
		if row0[i] != want {
			return nil
		}
	}
	h := bitsToBytes(row0[len(syncPattern) : len(syncPattern)+(headerLen+1)*8])
	if crc8(h[:headerLen]) != h[headerLen] || h[0]>>4 != version {
		return nil
	}
	cols := int(h[1])<<8 | int(h[2])
	rows := int(h[3])
	n := int(h[4])<<8 | int(h[5])
	if cols < minCols || cols > maxCols || rows < 1 || rows > maxRows {
		return nil
	}
	if n > maxPayload || n > rows*cols/8 {
		return nil
	}
	var bits []uint8
	for r := 1; r <= rows; r++ {
		bits = append(bits, rowBits(r, cols)...)
	}
	if len(bits) < n*8 {
		return nil
	}
	payload := bitsToBytes(bits[:n*8])
	if crc16(payload) != uint16(h[6])<<8|uint16(h[7]) {
		return nil
	}
	return payload
}

type Diag struct {
	Sync             int
	Block            float64
	OffsetX, OffsetY int
	EstimatedBlock   float64
}

type candidate struct {
	score  int
	b      float64
	dx, dy int
}

func decodeSignalDiag(img *GrayImage) ([]byte, Diag) {
	diag := Diag{}
	if img == nil {
		return nil, diag
	}
	est := estimateBlock(img)
	diag.EstimatedBlock = est
	seen := map[float64]bool{}
	var sweep []float64
	add := func(b float64) {
		k := math.Round(b*1000) / 1000
		if !seen[k] {
			seen[k] = true
			sweep = append(sweep, k)
		}
	}
	for _, b := range []float64{4, 2, 3, 6, 8, 5, 1, 1.5, 12, 16} {
		add(b)
	}
	for i := 16; i <= 320; i++ {
		add(float64(i) / 20)
	}
	var candidates []candidate
	for _, b := range sweep {
		for dy := 0; dy < 7; dy++ {
			for dx := 0; dx < 7; dx++ {
				s := syncScore(img, dx, dy, b)
				if s > diag.Sync {
					diag.Sync = s
					diag.Block = b
					diag.OffsetX, diag.OffsetY = dx, dy
				}
				if s >= 15 {
					candidates = append(candidates, candidate{s, b, dx, dy})
				}
			}
		}
	}
	// Rank by score, then offset, then closeness to the estimated
	// pitch. The grid is anchored at the top-left corner, so offsets
	// near (0,0) are overwhelmingly likely; ranking by pitch alone
	// fills the try budget with alias pitches at wrong offsets
	// (e.g. a true 11.25px pitch at 4K scored 16/16 at offset (5,0)
	// with pitch 10.6, and the exact candidate ranked past the
	// budget). Trying every pitch at (0,0) first reaches the true
	// pitch within a handful of attempts.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		oi := candidates[i].dx + candidates[i].dy
		oj := candidates[j].dx + candidates[j].dy
		if oi != oj {
			return oi < oj
		}
		if est > 0 {
			di := math.Abs(candidates[i].b - est)
			dj := math.Abs(candidates[j].b - est)
			if di != dj {
				return di < dj
			}
		}
		return candidates[i].b < candidates[j].b
	})
	if len(candidates) > 0 && candidates[0].score >= diag.Sync {
		diag.Sync = candidates[0].score
		diag.Block = candidates[0].b
		diag.OffsetX, diag.OffsetY = candidates[0].dx, candidates[0].dy
	}
	limit := min(400, len(candidates))
	for _, c := range candidates[:limit] {
		if out := tryGrid(img, c.dx, c.dy, c.b); out != nil {
			return out, diag
		}
	}
	limit = min(40, len(candidates))
	for _, c := range candidates[:limit] {
		if out := decodeRLE(img, c.dx, c.dy, c.b); out != nil {
			return out, diag
		}
	}
	return nil, diag
}

func decodeSignal(img *GrayImage) []byte {
	payload, _ := decodeSignalDiag(img)
	return payload
}

// scaleGrayBilinear downscales a GrayImage (used by --self-test to
// simulate a grid rendered at a different display size).
func scaleGrayBilinear(img *GrayImage, factor float64) *GrayImage {
	nw := max(1, int(float64(img.Width)*factor))
	nh := max(1, int(float64(img.Height)*factor))
	data := make([]byte, nw*nh)
	for y := 0; y < nh; y++ {
		sy := (float64(y)+0.5)/factor - 0.5
		y0 := int(math.Floor(sy))
		fy := sy - float64(y0)
		for x := 0; x < nw; x++ {
			sx := (float64(x)+0.5)/factor - 0.5
			x0 := int(math.Floor(sx))
			fx := sx - float64(x0)
			get := func(xx, yy int) float64 {
				xx = max(0, min(img.Width-1, xx))
				yy = max(0, min(img.Height-1, yy))
				return float64(img.Get(xx, yy))
			}
			v := get(x0, y0)*(1-fx)*(1-fy) + get(x0+1, y0)*fx*(1-fy) +
				get(x0, y0+1)*(1-fx)*fy + get(x0+1, y0+1)*fx*fy
			data[y*nw+x] = byte(max(0, min(255, int(math.Round(v)))))
		}
	}
	return &GrayImage{Width: nw, Height: nh, Stride: nw, Data: data}
}
