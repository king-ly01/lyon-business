package tools

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
)

// Never extract to disk or dereference external relationships. Charge every
// open, including repeated references to a single compressed part.
type officeReader struct {
	files map[string]*zip.File
	left  uint64
	out   strings.Builder
}

func (o *officeReader) scan(name string, visit func(*xml.Decoder, xml.Token) error) error {
	f := o.files[name]
	if f == nil {
		return fmt.Errorf("missing Office part %s", name)
	}
	if f.UncompressedSize64 > o.left {
		return errors.New("Office XML exceeds 32 MiB")
	}
	o.left -= f.UncompressedSize64
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	d := xml.NewDecoder(r)
	for {
		t, err := d.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if o.out.Len() > 4<<20 {
			return errors.New("Office output exceeds 4 MiB; narrow visible_cells")
		}
		if err := visit(d, t); err != nil {
			return err
		}
	}
}
func attr(el xml.StartElement, name string) string {
	for _, a := range el.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}
func (o *officeReader) targets(main string) (map[string]string, error) {
	dir := path.Dir(main)
	rels := path.Join(dir, "_rels", path.Base(main)+".rels")
	out := map[string]string{}
	if o.files[rels] == nil {
		return out, nil
	}
	return out, o.scan(rels, func(_ *xml.Decoder, t xml.Token) error {
		if el, ok := t.(xml.StartElement); ok && el.Name.Local == "Relationship" && attr(el, "TargetMode") != "External" {
			target := attr(el, "Target")
			if !strings.HasPrefix(target, "/") {
				target = path.Join(dir, target)
			}
			out[attr(el, "Id")] = strings.TrimPrefix(target, "/")
		}
		return nil
	})
}
func readOffice(f *os.File, size int64, ext string, opt mediaOptions) (string, error) {
	z, err := zip.NewReader(f, size)
	if err != nil {
		return "", err
	}
	o := officeReader{files: map[string]*zip.File{}, left: 32 << 20}
	for _, part := range z.File {
		o.files[part.Name] = part
	}
	switch ext {
	case ".xlsx":
		err = o.workbook(opt)
	case ".docx":
		err = o.text("word/document.xml", false)
	case ".pptx":
		err = o.slides()
	default:
		err = o.text("content.xml", true)
	}
	return strings.TrimSpace(o.out.String()), err
}
func (o *officeReader) slides() error {
	const main = "ppt/presentation.xml"
	rels, err := o.targets(main)
	if err != nil {
		return err
	}
	var slides []string
	if o.files[main] != nil {
		err = o.scan(main, func(_ *xml.Decoder, t xml.Token) error {
			if el, ok := t.(xml.StartElement); ok && el.Name.Local == "sldId" {
				for _, a := range el.Attr {
					if a.Name.Local == "id" && a.Name.Space != "" && rels[a.Value] != "" {
						slides = append(slides, rels[a.Value])
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if len(slides) == 0 {
		for name := range o.files {
			if strings.HasPrefix(name, "ppt/slides/slide") && strings.HasSuffix(name, ".xml") {
				slides = append(slides, name)
			}
		}
		sort.Slice(slides, func(i, j int) bool { return slideNumber(slides[i]) < slideNumber(slides[j]) })
	}
	for i, name := range slides {
		fmt.Fprintf(&o.out, "\n## Slide %d\n", i+1)
		if err := o.text(name, false); err != nil {
			return err
		}
		targets, err := o.targets(name)
		if err != nil {
			return err
		}
		notes := ""
		for _, target := range targets {
			if strings.HasPrefix(target, "ppt/notesSlides/") {
				notes = target
				break
			}
		}
		if notes == "" && len(targets) == 0 {
			notes = fmt.Sprintf("ppt/notesSlides/notesSlide%d.xml", slideNumber(name))
		}
		if o.files[notes] != nil {
			o.out.WriteString("\nNotes:\n")
			if err := o.text(notes, false); err != nil {
				return err
			}
		}
	}
	return nil
}
func slideNumber(name string) int {
	n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(path.Base(name), "slide"), ".xml"))
	return n
}
func (o *officeReader) text(name string, odf bool) error {
	var para, cell strings.Builder
	var row []string
	var inText, inPara, inCell, header bool
	return o.scan(name, func(_ *xml.Decoder, t xml.Token) error {
		switch el := t.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "p", "h":
				inPara = true
				para.Reset()
				if el.Name.Local == "h" {
					para.WriteString("# ")
				}
			case "pStyle":
				style := strings.ToLower(attr(el, "val"))
				if style == "title" || strings.HasPrefix(style, "heading") {
					n, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(style, "heading")))
					para.WriteString(strings.Repeat("#", max(1, min(n, 6))) + " ")
				}
			case "numPr", "buChar":
				para.WriteString("- ")
			case "tab":
				para.WriteByte('\t')
			case "br":
				para.WriteByte('\n')
			case "t":
				inText = true
			case "tbl", "table":
				header = true
			case "tc", "table-cell":
				inCell = true
				cell.Reset()
			case "tr", "table-row":
				row = nil
			}
		case xml.CharData:
			if inPara && (odf || inText) {
				para.Write(el)
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				inText = false
			case "p", "h":
				inPara = false
				s := strings.TrimSpace(para.String())
				if s != "" {
					if inCell {
						if cell.Len() != 0 {
							cell.WriteByte(' ')
						}
						cell.WriteString(s)
					} else {
						o.out.WriteString(s + "\n")
					}
				}
			case "tc", "table-cell":
				inCell = false
				row = append(row, strings.ReplaceAll(cell.String(), "|", `\|`))
			case "tr", "table-row":
				o.out.WriteString("| " + strings.Join(row, " | ") + " |\n")
				if header {
					o.out.WriteString("|" + strings.Repeat(" --- |", len(row)) + "\n")
					header = false
				}
				row = nil
			}
		}
		return nil
	})
}

type cellPos struct{ x, y int }

func parseCell(s string) (cellPos, error) {
	var p cellPos
	s = strings.ToUpper(s)
	for len(s) > 0 && s[0] >= 'A' && s[0] <= 'Z' {
		p.x = p.x*26 + int(s[0]-'A') + 1
		s = s[1:]
		if p.x > 16384 {
			break
		}
	}
	y, err := strconv.Atoi(s)
	if err != nil || y < 1 || y > 1048576 || p.x < 1 || p.x > 16384 {
		return p, errors.New("invalid A1 coordinate")
	}
	p.y = y
	return p, nil
}

type sheetString string

func (s *sheetString) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var b strings.Builder
	for {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			if el.Name.Local == "t" {
				var v string
				if err := d.DecodeElement(&v, &el); err != nil {
					return err
				}
				b.WriteString(v)
			}
		case xml.EndElement:
			if el.Name == start.Name {
				*s = sheetString(b.String())
				return nil
			}
		}
	}
}
func (o *officeReader) workbook(opt mediaOptions) error {
	const main = "xl/workbook.xml"
	rels, err := o.targets(main)
	if err != nil {
		return err
	}
	var names, paths []string
	err = o.scan(main, func(_ *xml.Decoder, t xml.Token) error {
		if el, ok := t.(xml.StartElement); ok && el.Name.Local == "sheet" {
			names = append(names, attr(el, "name"))
			target := rels[attr(el, "id")]
			if target == "" {
				target = fmt.Sprintf("xl/worksheets/sheet%d.xml", len(names))
			}
			paths = append(paths, target)
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(&o.out, "Sheets (%d): %s\n", len(names), strings.Join(names, ", "))
	if opt.Sheet != nil && (*opt.Sheet < 1 || *opt.Sheet > len(names)) {
		return errors.New("sheet_index out of range")
	}
	lo, hi := cellPos{1, 1}, cellPos{16384, 1048576}
	if opt.Cells != "" {
		a, b, ok := strings.Cut(opt.Cells, ":")
		if !ok {
			b = a
		}
		lo, err = parseCell(a)
		if err != nil {
			return err
		}
		hi, err = parseCell(b)
		if err != nil || lo.x > hi.x || lo.y > hi.y {
			return errors.New("invalid visible_cells range")
		}
	}
	var shared []sheetString
	const sst = "xl/sharedStrings.xml"
	if o.files[sst] != nil {
		err = o.scan(sst, func(d *xml.Decoder, t xml.Token) error {
			if el, ok := t.(xml.StartElement); ok && el.Name.Local == "si" {
				var v sheetString
				if err := d.DecodeElement(&v, &el); err != nil {
					return err
				}
				shared = append(shared, v)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for i, name := range names {
		if opt.Sheet != nil && i+1 != *opt.Sheet {
			continue
		}
		fmt.Fprintf(&o.out, "\n## Sheet %d: %s\n", i+1, name)
		err = o.scan(paths[i], func(d *xml.Decoder, t xml.Token) error {
			el, ok := t.(xml.StartElement)
			if !ok || el.Name.Local != "c" {
				return nil
			}
			ref := attr(el, "r")
			pos, err := parseCell(ref)
			if err != nil {
				return err
			}
			if pos.x < lo.x || pos.x > hi.x || pos.y < lo.y || pos.y > hi.y {
				return d.Skip()
			}
			var c struct {
				Value   string      `xml:"v"`
				Formula string      `xml:"f"`
				Inline  sheetString `xml:"is"`
			}
			if err := d.DecodeElement(&c, &el); err != nil {
				return err
			}
			v := c.Value
			switch attr(el, "t") {
			case "s":
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 || n >= len(shared) {
					return errors.New("invalid shared string index")
				}
				v = string(shared[n])
			case "inlineStr":
				v = string(c.Inline)
			case "b":
				v = strconv.FormatBool(v == "1" || v == "true")
			}
			if !opt.layer("data", true) {
				v = ""
			}
			if c.Formula != "" && opt.layer("formulas", true) {
				if v != "" {
					v += "  "
				}
				v += "=" + c.Formula
			}
			if v != "" {
				fmt.Fprintf(&o.out, "%s: %s\n", ref, v)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
