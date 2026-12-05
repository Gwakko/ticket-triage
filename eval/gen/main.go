// Command gen maintains the image part of the eval set (docs/spec/06_eval.md sections 2, 3.4, 3.5).
//
//	go run ./eval/gen              regenerate every file of images/synthetic/ from gen/synthetic.json
//	go run ./eval/gen -check       verify that the synthetic files on disk match the generator byte for byte
//	go run ./eval/gen -manifest    rewrite images/manifest.json from gen/synthetic.json and gen/licensed.json
//	go run ./eval/gen -licenses    rewrite images/LICENSES.md from images/manifest.json
//	go run ./eval/gen -sha256      rewrite MANIFEST.sha256 (every file of eval/ except itself)
//
// The generator uses only the standard library and golang.org/x/image. It has no randomness
// without a seed: running it twice gives identical bytes. Synthetic images cover technical edge
// cases only (flat and blank images, noise, tiny and animated images, metadata, a truncated file,
// screenshots with text) and placeholders of the fake_only classes. No synthetic image depicts a
// person or real content.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// spec is one synthetic image of gen/synthetic.json.
type spec struct {
	File     string   `json:"file"`
	Kind     string   `json:"kind"`
	Purpose  string   `json:"purpose"`
	Classes  []string `json:"classes"`
	Coverage string   `json:"coverage,omitempty"`
	Notes    string   `json:"notes,omitempty"`
	W        int      `json:"w,omitempty"`
	H        int      `json:"h,omitempty"`
	BG       string   `json:"bg,omitempty"`
	FG       string   `json:"fg,omitempty"`
	Accent   string   `json:"accent,omitempty"`
	Title    string   `json:"title,omitempty"`
	Lines    []string `json:"lines,omitempty"`
	Size     float64  `json:"size,omitempty"`
	Seed     uint64   `json:"seed,omitempty"`
	Frames   int      `json:"frames,omitempty"`
}

// record is one entry of images/manifest.json (06 section 3.5).
type record struct {
	File          string   `json:"file"`
	SHA256        string   `json:"sha256"`
	Kind          string   `json:"kind"`
	Source        string   `json:"source,omitempty"`
	URL           string   `json:"url,omitempty"`
	License       string   `json:"license,omitempty"`
	LicenseURL    string   `json:"license_url,omitempty"`
	Author        string   `json:"author,omitempty"`
	RetrievedAt   string   `json:"retrieved_at,omitempty"`
	Attribution   string   `json:"attribution,omitempty"`
	Modifications string   `json:"modifications,omitempty"`
	Generator     string   `json:"generator,omitempty"`
	Purpose       string   `json:"purpose,omitempty"`
	Classes       []string `json:"classes"`
	Coverage      string   `json:"coverage,omitempty"`
	Notes         string   `json:"notes"`
}

func main() {
	root := flag.String("root", "eval", "path to the eval directory")
	check := flag.Bool("check", false, "verify the synthetic files instead of writing them")
	manifest := flag.Bool("manifest", false, "rewrite images/manifest.json")
	licenses := flag.Bool("licenses", false, "rewrite images/LICENSES.md from images/manifest.json")
	sums := flag.Bool("sha256", false, "rewrite MANIFEST.sha256")
	flag.Parse()

	var err error
	switch {
	case *check:
		err = runCheck(*root)
	case *manifest:
		err = writeManifest(*root)
	case *licenses:
		err = writeLicenses(*root)
	case *sums:
		err = writeSums(*root)
	default:
		err = generate(*root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}

func loadSpecs(root string) ([]spec, error) {
	raw, err := os.ReadFile(filepath.Join(root, "gen", "synthetic.json"))
	if err != nil {
		return nil, err
	}
	var specs []spec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&specs); err != nil {
		return nil, fmt.Errorf("synthetic.json: %w", err)
	}
	seen := map[string]bool{}
	for _, s := range specs {
		if !strings.HasPrefix(s.File, "synthetic/") || seen[s.File] {
			return nil, fmt.Errorf("synthetic.json: bad or duplicate file %q", s.File)
		}
		seen[s.File] = true
	}
	return specs, nil
}

func generate(root string) error {
	specs, err := loadSpecs(root)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, "images", "synthetic")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, s := range specs {
		data, err := render(s)
		if err != nil {
			return fmt.Errorf("%s: %w", s.File, err)
		}
		if err := os.WriteFile(filepath.Join(root, "images", s.File), data, 0o644); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(os.Stdout, "gen: wrote %d synthetic images\n", len(specs))
	return nil
}

func runCheck(root string) error {
	specs, err := loadSpecs(root)
	if err != nil {
		return err
	}
	var bad []string
	for _, s := range specs {
		want, err := render(s)
		if err != nil {
			return fmt.Errorf("%s: %w", s.File, err)
		}
		got, err := os.ReadFile(filepath.Join(root, "images", s.File))
		if err != nil || !bytes.Equal(got, want) {
			bad = append(bad, s.File)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("files differ from the generator: %s", strings.Join(bad, ", "))
	}
	_, _ = fmt.Fprintf(os.Stdout, "gen: %d synthetic images match\n", len(specs))
	return nil
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeManifest(root string) error {
	specs, err := loadSpecs(root)
	if err != nil {
		return err
	}
	var out []record
	for _, s := range specs {
		data, err := os.ReadFile(filepath.Join(root, "images", s.File))
		if err != nil {
			return err
		}
		out = append(out, record{
			File: s.File, SHA256: sha(data), Kind: "synthetic", Generator: "eval/gen", Purpose: s.Purpose,
			Classes: s.Classes, Coverage: s.Coverage, Notes: s.Notes,
		})
	}
	raw, err := os.ReadFile(filepath.Join(root, "gen", "licensed.json"))
	if err != nil {
		return err
	}
	var lic []record
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&lic); err != nil {
		return fmt.Errorf("licensed.json: %w", err)
	}
	for _, r := range lic {
		data, err := os.ReadFile(filepath.Join(root, "images", r.File))
		if err != nil {
			return err
		}
		if r.SHA256 != sha(data) {
			return fmt.Errorf("licensed.json: sha256 of %s does not match the file", r.File)
		}
		r.Kind = "licensed"
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "images", "manifest.json"), append(data, '\n'), 0o644)
}

func writeLicenses(root string) error {
	raw, err := os.ReadFile(filepath.Join(root, "images", "manifest.json"))
	if err != nil {
		return err
	}
	var recs []record
	if err := json.Unmarshal(raw, &recs); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# Image licenses of the eval set\n\n")
	b.WriteString("Generated by `go run ./eval/gen -licenses` from `images/manifest.json`; do not edit by hand.\n\n")
	b.WriteString("Files under `synthetic/` are generated by `eval/gen` and carry no third-party rights.\n")
	b.WriteString("Files under `licensed/` are third-party works used under the licenses below.\n\n")
	n := 0
	for _, r := range recs {
		if r.Kind != "licensed" {
			continue
		}
		n++
		fmt.Fprintf(&b, "## %s\n\n", r.File)
		fmt.Fprintf(&b, "- Source: %s, %s\n", r.Source, r.URL)
		fmt.Fprintf(&b, "- Author: %s\n", r.Author)
		fmt.Fprintf(&b, "- License: %s (%s)\n", r.License, r.LicenseURL)
		fmt.Fprintf(&b, "- Attribution: %s\n", r.Attribution)
		fmt.Fprintf(&b, "- Modifications: %s\n", r.Modifications)
		fmt.Fprintf(&b, "- Retrieved: %s\n\n", r.RetrievedAt)
	}
	if n == 0 {
		b.WriteString("No licensed files.\n")
	}
	return os.WriteFile(filepath.Join(root, "images", "LICENSES.md"), []byte(b.String()), 0o644)
}

func writeSums(root string) error {
	var lines []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "MANIFEST.sha256" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines = append(lines, sha(data)+"  "+rel)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i][66:] < lines[j][66:] })
	return os.WriteFile(filepath.Join(root, "MANIFEST.sha256"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// render produces the bytes of one synthetic image.
func render(s spec) ([]byte, error) {
	switch s.Kind {
	case "flat":
		img := canvas(s.W, s.H, s.BG)
		if len(s.Lines) > 0 {
			if err := drawLines(img, s, 0); err != nil {
				return nil, err
			}
		}
		return encodePNG(img)
	case "screen":
		img, err := screen(s)
		if err != nil {
			return nil, err
		}
		return encodePNG(img)
	case "noise":
		return encodePNG(noise(s.W, s.H, s.Seed))
	case "tiny_gif":
		p := image.NewPaletted(image.Rect(0, 0, s.W, s.H), color.Palette{parseColor(s.BG), color.Black})
		var buf bytes.Buffer
		if err := gif.Encode(&buf, p, nil); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	case "tiny_png":
		return encodePNG(canvas(s.W, s.H, s.BG))
	case "animated_gif":
		return animated(s)
	case "exif_jpeg":
		img, err := screen(s)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
			return nil, err
		}
		return withEXIF(buf.Bytes()), nil
	case "png_text":
		img, err := screen(s)
		if err != nil {
			return nil, err
		}
		data, err := encodePNG(img)
		if err != nil {
			return nil, err
		}
		return withTextChunks(data)
	case "corrupt_jpeg":
		img, err := screen(s)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
			return nil, err
		}
		data := buf.Bytes()
		// Keep the headers and cut the entropy-coded data in the middle (EC-39).
		return slices.Clone(data[:len(data)*55/100]), nil
	}
	return nil, fmt.Errorf("unknown kind %q", s.Kind)
}

func parseColor(hexs string) color.NRGBA {
	h := strings.TrimPrefix(hexs, "#")
	if len(h) != 6 {
		return color.NRGBA{A: 255}
	}
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return color.NRGBA{A: 255}
	}
	return color.NRGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 255}
}

func canvas(w, h int, bg string) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: parseColor(bg)}, image.Point{}, draw.Src)
	return img
}

var faceCache = map[float64]font.Face{}

func face(size float64) (font.Face, error) {
	if size == 0 {
		size = 22
	}
	if f, ok := faceCache[size]; ok {
		return f, nil
	}
	ft, err := opentype.Parse(goregular.TTF)
	if err != nil {
		return nil, err
	}
	f, err := opentype.NewFace(ft, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		return nil, err
	}
	faceCache[size] = f
	return f, nil
}

// drawLines writes the lines of s top-down starting below y0.
func drawLines(img draw.Image, s spec, y0 int) error {
	f, err := face(s.Size)
	if err != nil {
		return err
	}
	fg := s.FG
	if fg == "" {
		fg = "#202020"
	}
	d := font.Drawer{Dst: img, Src: &image.Uniform{C: parseColor(fg)}, Face: f}
	step := f.Metrics().Height.Ceil() + 6
	y := y0 + step + 10
	for _, line := range s.Lines {
		d.Dot = fixed.P(28, y)
		d.DrawString(line)
		y += step
	}
	return nil
}

// screen draws a plain window: a title bar with the title and the lines below it.
func screen(s spec) (*image.NRGBA, error) {
	img := canvas(s.W, s.H, s.BG)
	accent := s.Accent
	if accent == "" {
		accent = "#3b5b8c"
	}
	bar := 0
	if s.Title != "" {
		bar = 48
		draw.Draw(img, image.Rect(0, 0, s.W, bar), &image.Uniform{C: parseColor(accent)}, image.Point{}, draw.Src)
		f, err := face(24)
		if err != nil {
			return nil, err
		}
		d := font.Drawer{Dst: img, Src: &image.Uniform{C: color.White}, Face: f, Dot: fixed.P(20, 32)}
		d.DrawString(s.Title)
	}
	if err := drawLines(img, s, bar); err != nil {
		return nil, err
	}
	return img, nil
}

// noise is seeded xorshift noise, identical on every run.
func noise(w, h int, seed uint64) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	x := seed | 1
	for i := 0; i < len(img.Pix); i += 4 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = uint8(x), uint8(x>>8), uint8(x>>16), 255
	}
	return img
}

func animated(s spec) ([]byte, error) {
	colors := []string{s.BG, s.Accent, s.FG}
	g := &gif.GIF{}
	for i := 0; i < s.Frames; i++ {
		src := canvas(s.W, s.H, colors[i%len(colors)])
		fs := s
		fs.Lines = []string{fmt.Sprintf("%s %d/%d", s.Title, i+1, s.Frames)}
		fs.FG = "#000000"
		if err := drawLines(src, fs, 0); err != nil {
			return nil, err
		}
		p := image.NewPaletted(src.Bounds(), palette.WebSafe)
		draw.Draw(p, p.Bounds(), src, image.Point{}, draw.Src)
		g.Image = append(g.Image, p)
		g.Delay = append(g.Delay, 50)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// tiffEXIF builds a little-endian TIFF block with Orientation = 6 and a GPS IFD pointing at an
// invented position in open water (0.5 N, 0.5 E), for the EXIF tests (EC-42).
func tiffEXIF() []byte {
	le := binary.LittleEndian
	var b bytes.Buffer
	w16 := func(v uint16) { _ = binary.Write(&b, le, v) }
	w32 := func(v uint32) { _ = binary.Write(&b, le, v) }
	b.WriteString("II")
	w16(42)
	w32(8)
	// IFD0 at 8: 2 entries -> 2 + 2*12 + 4 = 30 bytes, GPS IFD at 38.
	w16(2)
	w16(0x0112) // Orientation
	w16(3)
	w32(1)
	w16(6)
	w16(0)
	w16(0x8825) // GPSInfo
	w16(4)
	w32(1)
	w32(38)
	w32(0)
	// GPS IFD at 38: 4 entries -> 2 + 48 + 4 = 54 bytes, data at 92.
	w16(4)
	w16(1) // GPSLatitudeRef
	w16(2)
	w32(2)
	b.WriteString("N\x00\x00\x00")
	w16(2) // GPSLatitude
	w16(5)
	w32(3)
	w32(92)
	w16(3) // GPSLongitudeRef
	w16(2)
	w32(2)
	b.WriteString("E\x00\x00\x00")
	w16(4) // GPSLongitude
	w16(5)
	w32(3)
	w32(116)
	w32(0)
	for _, v := range []uint32{0, 1, 30, 1, 0, 1, 0, 1, 30, 1, 0, 1} {
		w32(v)
	}
	return b.Bytes()
}

func withEXIF(jpg []byte) []byte {
	payload := append([]byte("Exif\x00\x00"), tiffEXIF()...)
	seg := []byte{0xFF, 0xE1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}
	out := append([]byte{}, jpg[:2]...)
	out = append(out, seg...)
	out = append(out, payload...)
	return append(out, jpg[2:]...)
}

func chunk(typ string, data []byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
	b.WriteString(typ)
	b.Write(data)
	crc := crc32.NewIEEE()
	crc.Write([]byte(typ))
	crc.Write(data)
	_ = binary.Write(&b, binary.BigEndian, crc.Sum32())
	return b.Bytes()
}

// withTextChunks inserts tEXt, iTXt and eXIf chunks after IHDR (EC-43).
func withTextChunks(data []byte) ([]byte, error) {
	const ihdrEnd = 8 + 4 + 4 + 13 + 4
	if len(data) < ihdrEnd || string(data[12:16]) != "IHDR" {
		return nil, errors.New("unexpected PNG layout")
	}
	out := append([]byte{}, data[:ihdrEnd]...)
	out = append(out, chunk("tEXt", []byte("Comment\x00synthetic eval image, metadata test"))...)
	out = append(out, chunk("iTXt", []byte("Description\x00\x00\x00en\x00\x00metadata chunk for the sanitizer test"))...)
	out = append(out, chunk("eXIf", tiffEXIF())...)
	return append(out, data[ihdrEnd:]...), nil
}
