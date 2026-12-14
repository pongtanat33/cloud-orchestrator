// Package ingest turns an uploaded file into passages for the knowledge base:
// it extracts the text of .txt, .md and .pdf files and splits it into chunks
// small enough to embed.
package ingest

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

const (
	// ChunkChars is the target size of a chunk, in characters. About 500
	// tokens of English, fewer characters' worth of Thai.
	ChunkChars = 1500
	// overlap repeats the end of a chunk at the start of the next, so that a
	// sentence cut in two is still found.
	overlap = 200
	// MaxChunks bounds the embedding calls of one file.
	MaxChunks = 500
)

var (
	// ErrUnsupported is returned for extensions other than .txt, .md and .pdf.
	ErrUnsupported = errors.New("only .txt, .md and .pdf files are supported")
	// ErrNoText means the file has no extractable text, such as a scanned PDF.
	ErrNoText = errors.New("the file has no text (a scanned PDF needs OCR first)")
)

// Supported reports whether name has an extension Extract handles.
func Supported(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md", ".pdf":
		return true
	}
	return false
}

// ContentType is the MIME type stored for name.
func ContentType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".pdf":
		return "application/pdf"
	case ".md":
		return "text/markdown; charset=utf-8"
	}
	return "text/plain; charset=utf-8"
}

// Page is the text of one page; Number is 0 for formats without pages.
type Page struct {
	Number int
	Text   string
}

// Extract returns the text of a file, chosen by the extension of name.
func Extract(name string, data []byte) (pages []Page, err error) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md":
		data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
		if !utf8.Valid(data) {
			return nil, errors.New("the file is not UTF-8 text")
		}
		pages = []Page{{Text: string(data)}}
	case ".pdf":
		pages, err = extractPDF(data)
		if err != nil {
			return nil, err
		}
	default:
		return nil, ErrUnsupported
	}
	for _, p := range pages {
		if strings.TrimSpace(p.Text) != "" {
			return pages, nil
		}
	}
	return nil, ErrNoText
}

func extractPDF(data []byte) (pages []Page, err error) {
	// The PDF library panics on some malformed files.
	defer func() {
		if r := recover(); r != nil {
			pages, err = nil, fmt.Errorf("the PDF could not be read: %v", r)
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("the PDF could not be read: %w", err)
	}
	for i := 1; i <= r.NumPage(); i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		text, err := p.GetPlainText(nil)
		if err != nil {
			continue // one bad page should not lose the rest
		}
		pages = append(pages, Page{Number: i, Text: text})
	}
	return pages, nil
}

// Chunk is a passage to embed.
type Chunk struct {
	Page    int // 0 when unknown
	Content string
}

// Split cuts pages into chunks of about ChunkChars characters, preferring to
// cut at paragraph, line and sentence ends. Chunks do not cross pages.
func Split(pages []Page) []Chunk {
	var out []Chunk
	for _, p := range pages {
		text := []rune(normalize(p.Text))
		for start := 0; start < len(text); {
			end := min(start+ChunkChars, len(text))
			if end < len(text) {
				end = cutPoint(text, start, end)
			}
			if s := strings.TrimSpace(string(text[start:end])); s != "" {
				out = append(out, Chunk{Page: p.Number, Content: s})
			}
			if end == len(text) {
				break
			}
			start = max(end-overlap, start+1)
			// Start the overlap at a word boundary.
			for start < end && !unicode.IsSpace(text[start-1]) && end-start > overlap/2 {
				start++
			}
		}
	}
	return out
}

// cutPoint finds a good place to end a chunk in text[start:end], searching the
// last third.
func cutPoint(text []rune, start, end int) int {
	floor := start + (end-start)*2/3
	for _, sep := range []string{"\n\n", "\n", ". ", "。", " "} {
		s := []rune(sep)
		for i := end - len(s); i >= floor; i-- {
			if string(text[i:i+len(s)]) == sep {
				return i + len(s)
			}
		}
	}
	return end
}

// normalize folds runs of blank lines and spaces, which PDFs produce a lot of.
func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\x00", "")
	var b strings.Builder
	blank, space := 0, false
	for _, r := range s {
		switch {
		case r == '\n':
			blank++
			space = false
			if blank <= 2 {
				b.WriteRune(r)
			}
		case unicode.IsSpace(r):
			if !space && blank == 0 {
				b.WriteRune(' ')
			}
			space = true
		default:
			blank, space = 0, false
			b.WriteRune(r)
		}
	}
	return b.String()
}
