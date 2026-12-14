package ingest

import (
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExtractPlain(t *testing.T) {
	pages, err := Extract("a.MD", []byte("\xef\xbb\xbf# นโยบาย\nข้อ 1"))
	if err != nil || len(pages) != 1 || pages[0].Text != "# นโยบาย\nข้อ 1" {
		t.Fatalf("%+v %v", pages, err)
	}
	if _, err := Extract("a.txt", []byte("  \n ")); err != ErrNoText {
		t.Errorf("blank file: %v", err)
	}
	if _, err := Extract("a.txt", []byte{0xff, 0xfe}); err == nil {
		t.Error("invalid UTF-8 accepted")
	}
	if _, err := Extract("a.docx", []byte("x")); err != ErrUnsupported {
		t.Errorf("docx: %v", err)
	}
	if _, err := Extract("a.pdf", []byte("not a pdf")); err == nil {
		t.Error("broken PDF accepted")
	}
}

func TestSplit(t *testing.T) {
	para := strings.Repeat("คำ word ", 60) + ".\n\n" // ~480 runes
	text := strings.Repeat(para, 10)
	chunks := Split([]Page{{Number: 3, Text: text}, {Number: 4, Text: "short"}})
	if len(chunks) < 4 {
		t.Fatalf("only %d chunks", len(chunks))
	}
	for i, c := range chunks[:len(chunks)-1] {
		if n := utf8.RuneCountInString(c.Content); n > ChunkChars || n < 200 {
			t.Errorf("chunk %d has %d characters", i, n)
		}
		if c.Page != 3 {
			t.Errorf("chunk %d page %d", i, c.Page)
		}
	}
	last := chunks[len(chunks)-1]
	if last.Page != 4 || last.Content != "short" {
		t.Errorf("last chunk %+v", last)
	}
	if got := Split([]Page{{Text: strings.Repeat("x", 5000)}}); len(got) != 4 {
		t.Errorf("text without spaces: %d chunks", len(got))
	}
	if got := Split([]Page{{Text: "a\r\n\n\n\n\nb    c"}}); got[0].Content != "a\n\nb c" {
		t.Errorf("normalize: %q", got[0].Content)
	}
}

func TestExtractPDF(t *testing.T) {
	data, err := os.ReadFile("testdata/two-pages.pdf")
	if err != nil {
		t.Fatal(err)
	}
	pages, err := Extract("x.pdf", data)
	if err != nil || len(pages) != 2 || pages[1].Number != 2 ||
		!strings.Contains(pages[0].Text, "within 30 days") || !strings.Contains(pages[1].Text, "warranty") {
		t.Fatalf("%+v %v", pages, err)
	}
}
