package ocr

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	maxTextBytes  = 8 << 20
	maxPartBytes  = 24 << 20
	pageRunes     = 3500
	maxTextPages  = 2000
	maxMediaCount = 40
	maxMediaBytes = 50 << 20
)

var (
	htmlHidden = regexp.MustCompile(`(?is)<(script|style)\b.*?</(script|style)>`)
	htmlBreak  = regexp.MustCompile(`(?i)<(br|/p|/div|/li|/tr|/h[1-6])\b[^>]*>`)
	htmlTags   = regexp.MustCompile(`(?s)<[^>]*>`)
	partNumber = regexp.MustCompile(`(\d+)\.xml$`)
)

var textExtensions = extensionSet(`txt text md markdown csv tsv json jsonl xml html htm log yaml yml toml ini conf cfg env sql
go py js jsx ts tsx java kt c h cpp hpp cs rs rb php swift sh bash ps1 bat css scss vue tex srt vtt ics vcf eml`)

func extensionSet(list string) map[string]bool {
	set := map[string]bool{}
	for _, extension := range strings.Fields(list) {
		set["."+extension] = true
	}
	return set
}

func isText(mimeType, extension string) bool {
	return textExtensions[extension] || strings.HasPrefix(mimeType, "text/") || mimeType == "application/json" || mimeType == "application/xml"
}

func readTextFile(filename string, isHTML bool) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxTextBytes))
	if err != nil {
		return "", err
	}
	text := decodeText(data)
	if isHTML {
		text = htmlHidden.ReplaceAllString(text, " ")
		text = htmlBreak.ReplaceAllString(text, "\n")
		text = html.UnescapeString(htmlTags.ReplaceAllString(text, " "))
	}
	return text, nil
}

func decodeText(data []byte) string {
	little := bytes.HasPrefix(data, []byte{0xFF, 0xFE})
	if little || bytes.HasPrefix(data, []byte{0xFE, 0xFF}) {
		units := make([]uint16, 0, len(data)/2)
		for i := 2; i+1 < len(data); i += 2 {
			first, second := uint16(data[i]), uint16(data[i+1])
			if little {
				first, second = second, first
			}
			units = append(units, first<<8|second)
		}
		return string(utf16.Decode(units))
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	return strings.ReplaceAll(strings.ToValidUTF8(string(data), " "), "\x00", " ")
}

func splitPages(text string) []string {
	runes := []rune(strings.TrimSpace(text))
	var pages []string
	for len(runes) > 0 && len(pages) < maxTextPages {
		cut := min(pageRunes, len(runes))
		if cut < len(runes) {
			for i := cut - 1; i > pageRunes/2; i-- {
				if runes[i] == '\n' || runes[i] == ' ' {
					cut = i
					break
				}
			}
		}
		if page := strings.TrimSpace(string(runes[:cut])); page != "" {
			pages = append(pages, page)
		}
		runes = runes[cut:]
	}
	return pages
}

type officeDocument struct {
	archive *zip.ReadCloser
	pages   []string
	media   []*zip.File
}

func openOffice(filename string) (*officeDocument, error) {
	archive, err := zip.OpenReader(filename)
	if err != nil {
		return nil, fmt.Errorf("open document: %w", err)
	}
	document := &officeDocument{archive: archive}
	if err := document.extract(); err != nil {
		archive.Close()
		return nil, err
	}
	return document, nil
}

func (d *officeDocument) extract() error {
	parts := map[string]*zip.File{}
	var word, slides, sheets []string
	for _, file := range d.archive.File {
		name := file.Name
		parts[name] = file
		numbered := strings.HasSuffix(name, ".xml") && !strings.Contains(name, "_rels")
		switch {
		case name == "word/document.xml" || numbered && (strings.HasPrefix(name, "word/header") || strings.HasPrefix(name, "word/footer") || name == "word/footnotes.xml"):
			word = append(word, name)
		case numbered && (strings.HasPrefix(name, "ppt/slides/slide") || strings.HasPrefix(name, "ppt/notesSlides/notesSlide")):
			slides = append(slides, name)
		case numbered && strings.HasPrefix(name, "xl/worksheets/sheet"):
			sheets = append(sheets, name)
		case strings.Contains(name, "/media/") && len(d.media) < maxMediaCount:
			switch strings.ToLower(path.Ext(name)) {
			case ".png", ".jpg", ".jpeg", ".bmp", ".tif", ".tiff":
				d.media = append(d.media, file)
			}
		}
	}
	byNumber(slides)
	byNumber(sheets)
	var text strings.Builder
	for _, name := range word {
		if err := readPart(parts[name], func(r io.Reader) error { return decodeParagraphs(r, &text) }); err != nil {
			return err
		}
	}
	d.pages = append(d.pages, splitPages(text.String())...)
	for _, name := range slides {
		var slide strings.Builder
		if err := readPart(parts[name], func(r io.Reader) error { return decodeParagraphs(r, &slide) }); err != nil {
			return err
		}
		d.pages = append(d.pages, splitPages(slide.String())...)
	}
	if len(sheets) == 0 {
		return nil
	}
	var shared []string
	if part := parts["xl/sharedStrings.xml"]; part != nil {
		if err := readPart(part, func(r io.Reader) (err error) { shared, err = decodeSharedStrings(r); return }); err != nil {
			return err
		}
	}
	for _, name := range sheets {
		var sheet strings.Builder
		if err := readPart(parts[name], func(r io.Reader) error { return decodeSheet(r, shared, &sheet) }); err != nil {
			return err
		}
		d.pages = append(d.pages, splitPages(sheet.String())...)
	}
	return nil
}

func byNumber(names []string) {
	number := func(name string) int {
		if found := partNumber.FindStringSubmatch(name); len(found) == 2 {
			value, _ := strconv.Atoi(found[1])
			return value
		}
		return 0
	}
	sort.SliceStable(names, func(i, j int) bool { return number(names[i]) < number(names[j]) })
}

func readPart(file *zip.File, decode func(io.Reader) error) error {
	reader, err := file.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	limited := &io.LimitedReader{R: reader, N: maxPartBytes}
	if err := decode(limited); err != nil && limited.N > 0 {
		return fmt.Errorf("%s: %w", file.Name, err)
	}
	return nil
}

func eachToken(r io.Reader, visit func(*xml.Decoder, xml.Token) error) error {
	decoder := xml.NewDecoder(r)
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := visit(decoder, token); err != nil {
			return err
		}
	}
}

func decodeParagraphs(r io.Reader, out *strings.Builder) error {
	return eachToken(r, func(decoder *xml.Decoder, token xml.Token) error {
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "t":
				var text string
				if err := decoder.DecodeElement(&text, &element); err != nil {
					return err
				}
				out.WriteString(text)
			case "tab":
				out.WriteByte('\t')
			case "br", "cr":
				out.WriteByte('\n')
			}
		case xml.EndElement:
			if element.Name.Local == "p" {
				out.WriteByte('\n')
			}
		}
		return nil
	})
}

func decodeSharedStrings(r io.Reader) ([]string, error) {
	var values []string
	var current strings.Builder
	err := eachToken(r, func(decoder *xml.Decoder, token xml.Token) error {
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "si":
				current.Reset()
			case "t":
				var text string
				if err := decoder.DecodeElement(&text, &element); err != nil {
					return err
				}
				current.WriteString(text)
			}
		case xml.EndElement:
			if element.Name.Local == "si" {
				values = append(values, current.String())
			}
		}
		return nil
	})
	return values, err
}

func decodeSheet(r io.Reader, shared []string, out *strings.Builder) error {
	kind := ""
	return eachToken(r, func(decoder *xml.Decoder, token xml.Token) error {
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "c":
				kind = ""
				for _, attribute := range element.Attr {
					if attribute.Name.Local == "t" {
						kind = attribute.Value
					}
				}
			case "v", "t":
				var value string
				if err := decoder.DecodeElement(&value, &element); err != nil {
					return err
				}
				if kind == "s" {
					index, err := strconv.Atoi(strings.TrimSpace(value))
					if err != nil || index < 0 || index >= len(shared) {
						return nil
					}
					value = shared[index]
				}
				if out.Len() < maxTextBytes {
					out.WriteString(value + "\t")
				}
			}
		case xml.EndElement:
			if element.Name.Local == "row" {
				out.WriteByte('\n')
			}
		}
		return nil
	})
}

func extractMedia(file *zip.File, dir string, index int) (string, error) {
	reader, err := file.Open()
	if err != nil {
		return "", err
	}
	defer reader.Close()
	target := filepath.Join(dir, fmt.Sprintf("media-%d%s", index, strings.ToLower(path.Ext(file.Name))))
	out, err := os.Create(target)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(out, io.LimitReader(reader, maxMediaBytes))
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	return target, copyErr
}
