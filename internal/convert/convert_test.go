package convert

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestDocumentXMLIsValidWithControlCharacters(t *testing.T) {
	decoder := xml.NewDecoder(strings.NewReader(documentXML("page one\x0c\nA & B\x01\tend")))
	for {
		if _, err := decoder.Token(); err == io.EOF {
			return
		} else if err != nil {
			t.Fatalf("Word would reject this document: %v", err)
		}
	}
}
