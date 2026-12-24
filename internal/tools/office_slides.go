package tools

import (
	"fmt"
	"strings"
)

const drawingNS = "http://schemas.openxmlformats.org/drawingml/2006/main"
const slideNS = ` xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="` + drawingNS + `" xmlns:r="` + relNS + `"`
const colors = `<p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" accent4="accent4" accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/>`

func slideTree(shapes string) string {
	return `<p:cSld><p:spTree><p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr/>` + shapes + `</p:spTree></p:cSld>`
}
func slideTheme() string {
	var palette strings.Builder
	for i, name := range strings.Fields("dk1 lt1 dk2 lt2 accent1 accent2 accent3 accent4 accent5 accent6 hlink folHlink") {
		fmt.Fprintf(&palette, `<a:%s><a:srgbClr val="%s"/></a:%s>`, name, strings.Fields("14283E FFFFFF 235070 EEEEEE 247D90 1763AB E97C51 449865 794181 685632 0000FF 820081")[i], name)
	}
	const font = `<a:latin typeface="Arial"/><a:ea typeface=""/><a:cs typeface=""/>`
	const fill = `<a:solidFill><a:schemeClr val="phClr"/></a:solidFill>`
	return `<a:theme xmlns:a="` + drawingNS + `" name="Lyon"><a:themeElements><a:clrScheme name="Lyon">` + palette.String() + `</a:clrScheme><a:fontScheme name="Lyon"><a:majorFont>` + font + `</a:majorFont><a:minorFont>` + font + `</a:minorFont></a:fontScheme><a:fmtScheme name="Lyon"><a:fillStyleLst>` + strings.Repeat(fill, 3) + `</a:fillStyleLst><a:lnStyleLst>` + strings.Repeat(`<a:ln w="12700">`+fill+`</a:ln>`, 3) + `</a:lnStyleLst><a:effectStyleLst>` + strings.Repeat(`<a:effectStyle><a:effectLst/></a:effectStyle>`, 3) + `</a:effectStyleLst><a:bgFillStyleLst>` + strings.Repeat(fill, 3) + `</a:bgFillStyleLst></a:fmtScheme></a:themeElements></a:theme>`
}
func slidePara(text string, size int, bullet bool) string {
	props := ""
	if bullet {
		props = `<a:pPr marL="342900" indent="-342900"><a:buChar char="•"/></a:pPr>`
	}
	return fmt.Sprintf(`<a:p>%s<a:r><a:rPr sz="%d"/><a:t>%s</a:t></a:r></a:p>`, props, size, escaped(text))
}
func textShape(id, y, h int, body, placeholder string) string {
	return fmt.Sprintf(`<p:sp><p:nvSpPr><p:cNvPr id="%d" name="Text %d"/><p:cNvSpPr txBox="1"/><p:nvPr>%s</p:nvPr></p:nvSpPr><p:spPr><a:xfrm><a:off x="500000" y="%d"/><a:ext cx="11000000" cy="%d"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr><p:txBody><a:bodyPr><a:normAutofit/></a:bodyPr>%s</p:txBody></p:sp>`, id, id, placeholder, y, h, body)
}
func slideShapes(s officeBlock) string {
	var b, body strings.Builder
	b.WriteString(textShape(2, 200000, 750000, slidePara(s.Title, 3400, false), `<p:ph type="title"/>`))
	if s.Subtitle != "" {
		body.WriteString(slidePara(s.Subtitle, 2400, false))
	}
	for _, item := range s.Bullets {
		body.WriteString(slidePara(item, 2000, true))
	}
	cols := tableWidth(s.Table)
	h := 5200000
	if cols > 0 {
		h = 2200000
	}
	if body.Len() > 0 {
		b.WriteString(textShape(3, 1100000, h, body.String(), ""))
	}
	if cols == 0 {
		return b.String()
	}
	b.WriteString(`<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="4" name="Table"/><p:cNvGraphicFramePr/><p:nvPr/></p:nvGraphicFramePr><p:xfrm><a:off x="500000" y="3450000"/><a:ext cx="11000000" cy="3000000"/></p:xfrm><a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/table"><a:tbl><a:tblPr/><a:tblGrid>`)
	b.WriteString(strings.Repeat(fmt.Sprintf(`<a:gridCol w="%d"/>`, 11000000/cols), cols) + `</a:tblGrid>`)
	for i, row := range s.Table {
		fmt.Fprintf(&b, `<a:tr h="%d">`, 3000000/len(s.Table))
		fill := "FFFFFF"
		if i%2 == 0 {
			fill = "E4F1FA"
		}
		for j := range cols {
			b.WriteString(`<a:tc><a:txBody><a:bodyPr/>` + slidePara(tableValue(row, j), 1600, false) + `</a:txBody><a:tcPr><a:solidFill><a:srgbClr val="` + fill + `"/></a:solidFill></a:tcPr></a:tc>`)
		}
		b.WriteString(`</a:tr>`)
	}
	return b.String() + `</a:tbl></a:graphicData></a:graphic></p:graphicFrame>`
}
func (p *officePackage) presentation(slides []officeBlock) {
	p.part("ppt/theme/theme1.xml", "theme", slideTheme())
	p.part("ppt/slideMasters/slideMaster1.xml", pptType+"slideMaster", `<p:sldMaster`+slideNS+`>`+slideTree("")+colors+`<p:sldLayoutIdLst><p:sldLayoutId id="2147483649" r:id="rId1"/></p:sldLayoutIdLst></p:sldMaster>`)
	p.rels("ppt/slideMasters/_rels/slideMaster1.xml", relation(1, "slideLayout", "../slideLayouts/slideLayout1.xml")+relation(2, "theme", "../theme/theme1.xml"))
	p.part("ppt/slideLayouts/slideLayout1.xml", pptType+"slideLayout", `<p:sldLayout`+slideNS+` type="blank">`+slideTree("")+`</p:sldLayout>`)
	p.rels("ppt/slideLayouts/_rels/slideLayout1.xml", relation(1, "slideMaster", "../slideMasters/slideMaster1.xml"))
	p.part("ppt/notesMasters/notesMaster1.xml", pptType+"notesMaster", `<p:notesMaster`+slideNS+`>`+slideTree("")+colors+`</p:notesMaster>`)
	p.rels("ppt/notesMasters/_rels/notesMaster1.xml", relation(1, "theme", "../theme/theme1.xml"))
	var ids, rels strings.Builder
	rels.WriteString(relation(1, "slideMaster", "slideMasters/slideMaster1.xml") + relation(2, "notesMaster", "notesMasters/notesMaster1.xml"))
	for i, s := range slides {
		slide := fmt.Sprintf("slide%d.xml", i+1)
		notes := "notesS" + slide[1:]
		fmt.Fprintf(&ids, `<p:sldId id="%d" r:id="rId%d"/>`, 256+i, i+3)
		rels.WriteString(relation(i+3, "slide", "slides/"+slide))
		p.part("ppt/slides/"+slide, pptType+"slide", `<p:sld`+slideNS+`>`+slideTree(slideShapes(s))+`</p:sld>`)
		sr := relation(1, "slideLayout", "../slideLayouts/slideLayout1.xml")
		if s.Notes != "" {
			sr += relation(2, "notesSlide", "../notesSlides/"+notes)
			p.part("ppt/notesSlides/"+notes, pptType+"notesSlide", `<p:notes`+slideNS+`>`+slideTree(textShape(2, 3500000, 4000000, slidePara(s.Notes, 1400, false), `<p:ph type="body" idx="1"/>`))+`</p:notes>`)
			p.rels("ppt/notesSlides/_rels/"+notes, relation(1, "slide", "../slides/"+slide)+relation(2, "notesMaster", "../notesMasters/notesMaster1.xml"))
		}
		p.rels("ppt/slides/_rels/"+slide, sr)
	}
	p.rels("ppt/_rels/presentation.xml", rels.String())
	p.part("ppt/presentation.xml", pptType+"presentation.main", `<p:presentation`+slideNS+`><p:sldMasterIdLst><p:sldMasterId id="2147483648" r:id="rId1"/></p:sldMasterIdLst><p:notesMasterIdLst><p:notesMasterId r:id="rId2"/></p:notesMasterIdLst><p:sldIdLst>`+ids.String()+`</p:sldIdLst><p:sldSz cx="12192000" cy="6858000"/><p:notesSz cx="6858000" cy="9144000"/></p:presentation>`)
}
