package tools

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/king-ly01/lyon-business/internal/permissions"
)

type OfficeCreateTool struct{}

func (*OfficeCreateTool) Name() string                       { return "office_create" }
func (*OfficeCreateTool) Capability() permissions.Capability { return permissions.CapWrite }
func (*OfficeCreateTool) Description() string {
	return "Write DOCX sections, XLSX sheets (rows of strings, numbers, booleans, or =formulas), or PPTX slides with speaker notes. Tables are arrays of rows."
}
func (*OfficeCreateTool) Parameters() json.RawMessage {
	const rows = `{"type":"array","items":{"type":"array","items":{}}}`
	const list = `{"type":"array","items":{"type":"string"}}`
	return json.RawMessage(`{"type":"object","required":["path","format"],"properties":{"path":{"type":"string"},"format":{"enum":["docx","xlsx","pptx"]},"title":{"type":"string"},"sections":{"type":"array","items":{"type":"object","properties":{"heading":{"type":"string"},"paragraph":{"type":"string"},"bullets":` + list + `,"table":` + rows + `,"callout":{"type":"string"}}}},"sheets":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"rows":` + rows + `},"required":["rows"]}},"slides":{"type":"array","items":{"type":"object","properties":{"title":{"type":"string"},"subtitle":{"type":"string"},"bullets":` + list + `,"table":` + rows + `,"notes":{"type":"string"}}}}}}`)
}

type officeBlock struct {
	Title, Subtitle, Heading, Paragraph, Callout, Notes string
	Bullets                                             []string
	Table                                               [][]any
}
type officeRequest struct {
	Format, Path, Title string
	Sections, Slides    []officeBlock
	Sheets              []struct {
		Name string
		Rows [][]any
	}
}

func (*OfficeCreateTool) Execute(ctx context.Context, raw json.RawMessage, env *Env) (string, error) {
	var req officeRequest
	if err := decodeArgs(raw, &req); err != nil {
		return "", err
	}
	if env == nil || !strings.EqualFold(filepath.Ext(req.Path), "."+req.Format) {
		return "", errors.New("workspace and matching Office file extension required")
	}
	root, name, err := openWriteTarget(env.Workspace, req.Path)
	if err != nil {
		return "", err
	}
	defer root.Close()
	mode := os.FileMode(0644)
	if st, err := root.Lstat(name); err == nil {
		if !st.Mode().IsRegular() {
			return "", errors.New("refusing non-regular Office target")
		}
		mode = st.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return "", err
	}
	data, err := req.build()
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := root.WriteFile(name, data, mode); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(data), req.Path), nil
}

const relNS = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
const sheetNS = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
const wordNS = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
const pptType = "presentationml."

type officePackage struct {
	zip   *zip.Writer
	types strings.Builder
	err   error
}

func (p *officePackage) part(name, kind, body string) {
	if p.err != nil {
		return
	}
	if kind != "" {
		fmt.Fprintf(&p.types, `<Override PartName="/%s" ContentType="application/vnd.openxmlformats-officedocument.%s+xml"/>`, name, kind)
	}
	data := []byte(body)
	w, err := p.zip.CreateRaw(&zip.FileHeader{Name: name, Method: zip.Store, ReaderVersion: 20, CreatorVersion: 20, CRC32: crc32.ChecksumIEEE(data), CompressedSize64: uint64(len(data)), UncompressedSize64: uint64(len(data))})
	if err == nil {
		_, err = w.Write(data)
	}
	p.err = err
}
func relation(id int, kind, target string) string {
	return fmt.Sprintf(`<Relationship Id="rId%d" Type="%s/%s" Target="%s"/>`, id, relNS, kind, target)
}
func (p *officePackage) rels(name, body string) {
	p.part(name+".rels", "", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+body+`</Relationships>`)
}
func (req *officeRequest) build() ([]byte, error) {
	for _, blocks := range [][]officeBlock{req.Sections, req.Slides} {
		for _, block := range blocks {
			if cols := tableWidth(block.Table); cols > 256 || cols*len(block.Table) > 100000 {
				return nil, errors.New("table dimensions too large")
			}
		}
	}
	var buf bytes.Buffer
	p := officePackage{zip: zip.NewWriter(&buf)}
	p.types.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>`)
	var main string
	switch req.Format {
	case "docx":
		main = "word/document.xml"
		p.word(req)
	case "xlsx":
		main = "xl/workbook.xml"
		if err := p.excel(req); err != nil {
			return nil, err
		}
	case "pptx":
		main = "ppt/presentation.xml"
		if len(req.Slides) == 0 {
			return nil, errors.New("slides required")
		}
		p.presentation(req.Slides)
	default:
		return nil, errors.New("invalid Office format")
	}
	p.rels("_rels/", relation(1, "officeDocument", main))
	p.part("[Content_Types].xml", "", p.types.String()+"</Types>")
	if p.err != nil {
		return nil, p.err
	}
	if err := p.zip.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
func escaped(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}
func paragraph(style, text string) string {
	props := ""
	switch style {
	case "Title", "Heading1":
		props = `<w:pPr><w:pStyle w:val="` + style + `"/></w:pPr>`
	case "bullet":
		props = `<w:pPr><w:numPr><w:ilvl w:val="0"/><w:numId w:val="1"/></w:numPr></w:pPr>`
	case "callout":
		props = `<w:pPr><w:shd w:fill="E4F1FA"/></w:pPr>`
	}
	return `<w:p>` + props + `<w:r><w:t xml:space="preserve">` + escaped(text) + `</w:t></w:r></w:p>`
}
func (p *officePackage) word(req *officeRequest) {
	const kind = "wordprocessingml."
	p.rels("word/_rels/document.xml", relation(1, "numbering", "numbering.xml")+relation(2, "styles", "styles.xml"))
	p.part("word/numbering.xml", kind+"numbering", `<w:numbering xmlns:w="`+wordNS+`"><w:abstractNum w:abstractNumId="0"><w:lvl w:ilvl="0"><w:numFmt w:val="bullet"/><w:lvlText w:val="•"/><w:pPr><w:ind w:left="720" w:hanging="360"/></w:pPr></w:lvl></w:abstractNum><w:num w:numId="1"><w:abstractNumId w:val="0"/></w:num></w:numbering>`)
	p.part("word/styles.xml", kind+"styles", `<w:styles xmlns:w="`+wordNS+`"><w:style w:type="paragraph" w:styleId="Title"><w:name w:val="Title"/><w:rPr><w:b/><w:sz w:val="40"/></w:rPr></w:style><w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:pPr><w:outlineLvl w:val="0"/></w:pPr><w:rPr><w:b/><w:sz w:val="32"/></w:rPr></w:style></w:styles>`)
	var b strings.Builder
	if req.Title != "" {
		b.WriteString(paragraph("Title", req.Title))
	}
	for _, s := range req.Sections {
		if s.Heading != "" {
			b.WriteString(paragraph("Heading1", s.Heading))
		}
		if s.Paragraph != "" {
			b.WriteString(paragraph("", s.Paragraph))
		}
		for _, item := range s.Bullets {
			b.WriteString(paragraph("bullet", item))
		}
		if cols := tableWidth(s.Table); cols > 0 {
			col := fmt.Sprintf(`<w:gridCol w:w="%d"/>`, 9000/cols)
			b.WriteString(`<w:tbl><w:tblPr/><w:tblGrid>` + strings.Repeat(col, cols) + `</w:tblGrid>`)
			for _, row := range s.Table {
				b.WriteString(`<w:tr>`)
				for j := range cols {
					b.WriteString(`<w:tc>` + paragraph("", tableValue(row, j)) + `</w:tc>`)
				}
				b.WriteString(`</w:tr>`)
			}
			b.WriteString(`</w:tbl>`)
		}
		if s.Callout != "" {
			b.WriteString(paragraph("callout", s.Callout))
		}
	}
	p.part("word/document.xml", kind+"document.main", `<w:document xmlns:w="`+wordNS+`"><w:body>`+b.String()+`<w:sectPr/></w:body></w:document>`)
}
func tableWidth(rows [][]any) int {
	n := 0
	for _, r := range rows {
		n = max(n, len(r))
	}
	return n
}
func tableValue(row []any, i int) string {
	if i >= len(row) || row[i] == nil {
		return ""
	}
	return fmt.Sprint(row[i])
}
func columnName(n int) string {
	var s string
	for n > 0 {
		n--
		s = string(rune('A'+n%26)) + s
		n /= 26
	}
	return s
}
func (p *officePackage) excel(req *officeRequest) error {
	if len(req.Sheets) == 0 {
		return errors.New("sheets required")
	}
	const kind = "spreadsheetml."
	var sheets, rels strings.Builder
	seen := map[string]bool{}
	for i, s := range req.Sheets {
		id := i + 1
		name := s.Name
		if name == "" {
			name = fmt.Sprintf("Sheet%d", id)
		}
		key := strings.ToLower(name)
		if seen[key] || utf8.RuneCountInString(name) > 31 || strings.ContainsAny(name, `:\/?*[]`) || strings.Trim(name, "'") != name || len(s.Rows) > 1048576 || tableWidth(s.Rows) > 16384 {
			return errors.New("invalid or duplicate sheet name or dimensions")
		}
		seen[key] = true
		target := fmt.Sprintf("worksheets/sheet%d.xml", id)
		rels.WriteString(relation(id, "worksheet", target))
		fmt.Fprintf(&sheets, `<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, escaped(name), id, id)
		var b strings.Builder
		for r, row := range s.Rows {
			fmt.Fprintf(&b, `<row r="%d">`, r+1)
			for j, v := range row {
				if v == nil {
					continue
				}
				ref := columnName(j+1) + strconv.Itoa(r+1)
				typ := "n"
				value := ""
				switch x := v.(type) {
				case string:
					if strings.HasPrefix(x, "=") {
						if len(x) < 2 || len(x) > 8193 {
							return errors.New("invalid formula length")
						}
						value = `<f>` + escaped(x[1:]) + `</f>`
					} else {
						typ = "inlineStr"
						value = `<is><t xml:space="preserve">` + escaped(x) + `</t></is>`
					}
				case bool:
					typ = "b"
					value = "<v>0</v>"
					if x {
						value = "<v>1</v>"
					}
				case float64, json.Number:
					value = "<v>" + fmt.Sprint(x) + "</v>"
				default:
					return fmt.Errorf("unsupported cell value at %s", ref)
				}
				fmt.Fprintf(&b, `<c r="%s" t="%s">%s</c>`, ref, typ, value)
			}
			b.WriteString("</row>")
		}
		p.part("xl/"+target, kind+"worksheet", `<worksheet xmlns="`+sheetNS+`"><sheetData>`+b.String()+`</sheetData></worksheet>`)
	}
	p.part("xl/workbook.xml", kind+"sheet.main", `<workbook xmlns="`+sheetNS+`" xmlns:r="`+relNS+`"><sheets>`+sheets.String()+`</sheets><calcPr calcId="0" fullCalcOnLoad="1"/></workbook>`)
	p.rels("xl/_rels/workbook.xml", rels.String())
	return nil
}
