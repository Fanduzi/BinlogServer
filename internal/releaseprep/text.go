// Package releaseprep turns raw file bytes into the text the checks read.
package releaseprep

import (
	"encoding/binary"
	"html"
	"path"
	"regexp"
	"strings"
	"unicode/utf16"
)

// binaryMediaExts lists file extensions for binary and media assets that never
// carry editable release text and would otherwise bloat or corrupt text scans.
// Vector/text formats such as .svg are intentionally excluded so they stay scanned.
var binaryMediaExts = map[string]bool{
	// Video
	".mp4": true, ".m4v": true, ".mov": true, ".webm": true, ".avi": true, ".mkv": true, ".ogv": true,
	// Audio
	".mp3": true, ".wav": true, ".ogg": true, ".flac": true, ".m4a": true, ".aac": true, ".opus": true,
	// Raster images and icons
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".ico": true,
	".bmp": true, ".tif": true, ".tiff": true, ".avif": true, ".heic": true, ".psd": true,
	// Fonts
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	// Documents and archives
	".pdf": true, ".zip": true, ".gz": true, ".tgz": true, ".tar": true,
	".bz2": true, ".xz": true, ".zst": true, ".7z": true, ".rar": true, ".br": true,
	// Compiled and binary database artifacts
	".wasm": true, ".exe": true, ".dll": true, ".so": true, ".dylib": true,
	".a": true, ".o": true, ".class": true, ".jar": true, ".pyc": true, ".sqlite": true, ".db": true,
}

var binaryMagicPrefixes = []string{
	"\x89PNG\r\n\x1a\n",       // PNG
	"\xff\xd8\xff",            // JPEG
	"GIF87a",                  // GIF87a
	"GIF89a",                  // GIF89a
	"%PDF-1.",                 // PDF 1.x
	"%PDF-2.",                 // PDF 2.x
	"PK\x03\x04",              // ZIP / Office / JAR
	"\x1f\x8b\x08",            // GZIP
	"\xfd7zXZ\x00",            // XZ
	"\x28\xb5\x2f\xfd",        // Zstandard
	"\x1a\x45\xdf\xa3",        // WebM / Matroska (EBML)
	"\x7fELF",                 // ELF binary
	"\x00asm\x01\x00\x00\x00", // WebAssembly
	"\xfebin",                 // MySQL binary log
}

// isBinaryMediaPath reports whether p has a known binary or media extension.
func isBinaryMediaPath(p string) bool {
	return binaryMediaExts[strings.ToLower(path.Ext(p))]
}

// hasBinarySignature reports whether raw starts with the magic bytes of a known
// binary or media container. UTF-8, UTF-16 (with or without BOM), Latin-1, and
// text files containing stray NUL bytes do not match and remain scanned.
func hasBinarySignature(raw string) bool {
	for _, prefix := range binaryMagicPrefixes {
		if strings.HasPrefix(raw, prefix) {
			return true
		}
	}
	if len(raw) >= 12 && raw[0] == 0 && raw[1] == 0 && raw[4:8] == "ftyp" {
		return true // ISO BMFF media container (MP4/MOV/M4V/AVIF/HEIC)
	}
	if len(raw) >= 12 && raw[:4] == "RIFF" {
		kind := raw[8:12]
		return kind == "WEBP" || kind == "WAVE" || kind == "AVI "
	}
	if len(raw) >= 8 && (raw[:4] == "wOFF" || raw[:4] == "wOF2") {
		flavor := raw[4:8]
		return flavor == "\x00\x01\x00\x00" || flavor == "OTTO" || flavor == "true"
	}
	return false
}

// isBinaryFile reports whether a tracked file should be skipped as a binary or
// media asset by path extension or leading binary magic signature.
func isBinaryFile(p, raw string) bool {
	return isBinaryMediaPath(p) || hasBinarySignature(raw)
}

// decodeText returns the text of a file as stored. No text file is skipped for
// its encoding: a UTF-16 file with a BOM is decoded, a UTF-8 BOM dropped,
// NUL bytes removed (so UTF-16 without a BOM still reads as text), and invalid
// UTF-8 replaced with U+FFFD.
func decodeText(raw string) string {
	switch {
	case strings.HasPrefix(raw, "\xff\xfe"):
		return decodeUTF16(raw[2:], binary.LittleEndian)
	case strings.HasPrefix(raw, "\xfe\xff"):
		return decodeUTF16(raw[2:], binary.BigEndian)
	}
	raw = strings.TrimPrefix(raw, "\xef\xbb\xbf")
	raw = strings.ReplaceAll(raw, "\x00", "")
	return strings.ToValidUTF8(raw, "\uFFFD")
}

func decodeUTF16(b string, order binary.ByteOrder) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = order.Uint16([]byte(b[2*i : 2*i+2]))
	}
	return string(utf16.Decode(u))
}

// hasMarkup reports whether path renders HTML: pages and Markdown (whose
// inline HTML renders).
func hasMarkup(path string) bool {
	return strings.HasSuffix(path, ".html") || strings.HasSuffix(path, ".htm") || strings.HasSuffix(path, ".md")
}

var (
	// An unclosed element runs to the end of the file.
	templateRE = regexp.MustCompile(`(?is)<template\b.*?(?:</template\s*>|$)`)
	styleRE    = regexp.MustCompile(`(?is)<style\b.*?(?:</style\s*>|$)`)
	scriptRE   = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)(?:</script\s*>|$)`)
	htmlTagRE  = regexp.MustCompile(`<[A-Za-z/!?][^<>]*>`)
	// A block element breaks text, so "v1</p><p>— latest" does not read as one run.
	blockTagRE = regexp.MustCompile(`(?i)^</?(?:p|div|li|ul|ol|br|hr|h[1-6]|section|article|header|footer|nav|table|tr|td|th|pre|body|html|head|title|details|summary|blockquote|main|aside)\b`)
	wsRE       = regexp.MustCompile(`[ \t\r\n\f]+`)
)

// shownText is the text a page shows a reader, as cheap normalization only:
// no HTML comments, no <template>, <script> or <style> content, no tags (so
// no attribute such as <meta content>), entities decoded, whitespace
// collapsed, and a line break at each block element.
func shownText(body string) string {
	s := stripHTMLComments(body)
	for _, re := range []*regexp.Regexp{templateRE, scriptRE, styleRE} {
		s = re.ReplaceAllString(s, "\n")
	}
	s = wsRE.ReplaceAllString(s, " ")
	s = htmlTagRE.ReplaceAllStringFunc(s, func(tag string) string {
		if blockTagRE.MatchString(tag) {
			return "\n"
		}
		return ""
	})
	return html.UnescapeString(s)
}

// attrOf returns attribute name of the first <elem> tag outside comments.
func attrOf(body, elem, name string) (string, bool) {
	tag := regexp.MustCompile(`(?is)<` + regexp.QuoteMeta(elem) + `\b[^>]*>`).FindString(stripHTMLComments(body))
	m := regexp.MustCompile(`(?is)\s` + regexp.QuoteMeta(name) + `\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`).FindStringSubmatch(tag)
	if m == nil {
		return "", false
	}
	return html.UnescapeString(m[1] + m[2] + m[3]), true
}

// scriptBodies returns the text inside every <script> element.
func scriptBodies(body string) []string {
	var out []string
	for _, m := range scriptRE.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}
