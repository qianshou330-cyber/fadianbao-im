package api

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

// writeXLSX writes a minimal, standards-compliant OOXML (.xlsx) workbook with a
// single worksheet using inline strings (t="inlineStr") so Excel, WPS Office,
// LibreOffice and Python openpyxl open Chinese & Unicode cells with zero external
// dependencies.
func writeXLSX(w io.Writer, sheetName string, headers []string, rows [][]string) error {
	if strings.TrimSpace(sheetName) == "" {
		sheetName = "Users"
	}
	zw := zip.NewWriter(w)

	writePart := func(name, content string) error {
		f, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = io.WriteString(f, content)
		return err
	}

	contentTypes := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
		`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>` +
		`<Default Extension="xml" ContentType="application/xml"/>` +
		`<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>` +
		`<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>` +
		`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>` +
		`</Types>`
	if err := writePart("[Content_Types].xml", contentTypes); err != nil {
		_ = zw.Close()
		return err
	}

	rootRels := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>` +
		`</Relationships>`
	if err := writePart("_rels/.rels", rootRels); err != nil {
		_ = zw.Close()
		return err
	}

	wbRels := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` +
		`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>` +
		`<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>` +
		`</Relationships>`
	if err := writePart("xl/_rels/workbook.xml.rels", wbRels); err != nil {
		_ = zw.Close()
		return err
	}

	wbXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">` +
		`<sheets><sheet name="` + escapeXMLAttr(sheetName) + `" sheetId="1" r:id="rId1"/></sheets>` +
		`</workbook>`
	if err := writePart("xl/workbook.xml", wbXML); err != nil {
		_ = zw.Close()
		return err
	}

	stylesXML := `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` +
		`<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
		`<fonts count="2"><font><sz val="11"/><name val="Calibri"/></font><font><b/><sz val="11"/><name val="Calibri"/></font></fonts>` +
		`<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>` +
		`<borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders>` +
		`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
		`<cellXfs count="2"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/><xf numFmtId="0" fontId="1" fillId="0" borderId="0" xfId="0" applyFont="1"/></cellXfs>` +
		`</styleSheet>`
	if err := writePart("xl/styles.xml", stylesXML); err != nil {
		_ = zw.Close()
		return err
	}

	sf, err := zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		_ = zw.Close()
		return err
	}
	if _, err := io.WriteString(sf, `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`+
		`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`); err != nil {
		_ = zw.Close()
		return err
	}

	writeRow := func(rowNum int, cells []string, styleIdx int) error {
		var sb strings.Builder
		fmt.Fprintf(&sb, `<row r="%d">`, rowNum)
		for colIdx, val := range cells {
			ref := fmt.Sprintf("%s%d", xlsxColName(colIdx), rowNum)
			clean := sanitizeXMLText(val)
			if styleIdx == 0 {
				clean = sanitizeSpreadsheetFormula(clean)
			}
			if styleIdx > 0 {
				fmt.Fprintf(&sb, `<c r="%s" s="%d" t="inlineStr"><is><t xml:space="preserve">`, ref, styleIdx)
			} else {
				fmt.Fprintf(&sb, `<c r="%s" t="inlineStr"><is><t xml:space="preserve">`, ref)
			}
			_ = xml.EscapeText(&sb, []byte(clean))
			sb.WriteString(`</t></is></c>`)
		}
		sb.WriteString(`</row>`)
		_, err := io.WriteString(sf, sb.String())
		return err
	}

	rowNum := 1
	if len(headers) > 0 {
		if err := writeRow(rowNum, headers, 1); err != nil {
			_ = zw.Close()
			return err
		}
		rowNum++
	}
	for _, r := range rows {
		if err := writeRow(rowNum, r, 0); err != nil {
			_ = zw.Close()
			return err
		}
		rowNum++
	}

	if _, err := io.WriteString(sf, `</sheetData></worksheet>`); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

func xlsxColName(idx int) string {
	var chars []byte
	for n := idx + 1; n > 0; {
		n--
		chars = append(chars, byte('A'+(n%26)))
		n /= 26
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

func escapeXMLAttr(s string) string {
	var sb strings.Builder
	_ = xml.EscapeText(&sb, []byte(sanitizeXMLText(s)))
	return sb.String()
}

func sanitizeXMLText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == 0x9 || r == 0xA || r == 0xD || (r >= 0x20 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD) || (r >= 0x10000 && r <= 0x10FFFF) {
			return r
		}
		return -1
	}, s)
}

func sanitizeSpreadsheetFormula(cell string) string {
	if cell == "" {
		return ""
	}
	trimmed := strings.TrimLeft(cell, " \t\r\n")
	if trimmed != "" {
		switch trimmed[0] {
		case '=', '+', '-', '@':
			return "'" + cell
		}
	}
	switch cell[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + cell
	}
	return cell
}
