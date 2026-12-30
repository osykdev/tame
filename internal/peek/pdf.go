package peek

import (
	"bytes"
	"compress/zlib"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const maxPDFReadBytes = 4 << 20 // Read up to 4MB per PDF for fast local peeking

var (
	rePDFTitle       = regexp.MustCompile(`/Title\s*(\((?:\\.|[^\\)])*\)|<[0-9A-Fa-f\s]+>)`)
	rePDFSubject     = regexp.MustCompile(`/Subject\s*(\((?:\\.|[^\\)])*\)|<[0-9A-Fa-f\s]+>)`)
	rePDFPageCount   = regexp.MustCompile(`/Type\s*/Page\b`)
	rePDFStream      = regexp.MustCompile(`(?s)stream\r?\n(.*?)\r?\nendstream`)
	reCMapBFCharBlk  = regexp.MustCompile(`(?s)beginbfchar(.*?)endbfchar`)
	reCMapBFRangeBlk = regexp.MustCompile(`(?s)beginbfrange(.*?)endbfrange`)
	reCMapHexPair    = regexp.MustCompile(`<([0-9A-Fa-f]+)>\s*<([0-9A-Fa-f]+)>`)
	reCMapRangeLine  = regexp.MustCompile(`<([0-9A-Fa-f]+)>\s*<([0-9A-Fa-f]+)>\s*(?:<([0-9A-Fa-f]+)>|\[([^\]]+)\])`)
	rePDFTextBlock   = regexp.MustCompile(`(?s)BT\b(.*?)\bET`)
	rePDFTJArray     = regexp.MustCompile(`\[(.*?)\]\s*TJ`)
	rePDFTjOp        = regexp.MustCompile(`(\((?:\\.|[^\\)])*\)|<[0-9A-Fa-f\s]+>)\s*(?:Tj|'|")`)
	rePDFToken       = regexp.MustCompile(`\((?:\\.|[^\\)])*\)|<[0-9A-Fa-f\s]+>`)
)

// extractPDFText extracts Info metadata (/Title, /Subject) and readable text from the
// first pages of a PDF using pure Go (FlateDecode + ToUnicode CMap decoding for Korean/CJK).
// If the PDF contains no extractable text streams (e.g. a camera/scanner image PDF), it
// reports a concise scanned-PDF summary with page count.
func extractPDFText(absPath string, maxChars int) string {
	f, err := os.Open(absPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxPDFReadBytes))
	if err != nil || !bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) {
		return ""
	}

	var parts []string
	if m := rePDFTitle.FindSubmatch(data); len(m) >= 2 {
		if t := cleanSnippet(decodePDFMetaString(m[1])); t != "" && !isGenericPDFTitle(t) {
			parts = append(parts, "title: "+t)
		}
	}
	if m := rePDFSubject.FindSubmatch(data); len(m) >= 2 {
		if s := cleanSnippet(decodePDFMetaString(m[1])); s != "" {
			parts = append(parts, "subject: "+s)
		}
	}

	// Decompress FlateDecode streams, separating ToUnicode CMaps from content streams.
	streamMatches := rePDFStream.FindAllSubmatch(data, 64)
	cmap := make(map[string]string)
	var contentStreams [][]byte

	for _, sm := range streamMatches {
		raw := sm[1]
		dec := tryFlateDecompress(raw)
		if dec == nil {
			dec = raw
		}
		if bytes.Contains(dec, []byte("beginbfchar")) || bytes.Contains(dec, []byte("beginbfrange")) {
			parseToUnicodeCMap(dec, cmap)
			continue
		}
		if bytes.Contains(dec, []byte("BT")) && (bytes.Contains(dec, []byte("Tj")) || bytes.Contains(dec, []byte("TJ"))) {
			contentStreams = append(contentStreams, dec)
			if len(contentStreams) >= 4 {
				// First few content streams are more than enough for a 260-char peek.
				break
			}
		}
	}

	var textBuf strings.Builder
	for _, cs := range contentStreams {
		if textBuf.Len() >= maxChars*4 {
			break
		}
		extractTextFromContentStream(cs, cmap, &textBuf, maxChars*4)
	}

	body := cleanSnippet(textBuf.String())
	if readableScore(body) >= 4 {
		parts = append(parts, body)
	}

	if len(parts) > 0 {
		return truncateRunes(strings.Join(parts, " · "), maxChars)
	}

	pages := len(rePDFPageCount.FindAllIndex(data, 200))
	if pages <= 0 {
		pages = 1
	}
	return fmt.Sprintf("scanned image PDF (%d page(s), no embedded text)", pages)
}

func isGenericPDFTitle(t string) bool {
	low := strings.ToLower(strings.TrimSpace(t))
	switch low {
	case "untitled", "document", "safari", "print", "microsoft word", "hwp", "무제":
		return true
	}
	return false
}

func tryFlateDecompress(raw []byte) []byte {
	r, err := zlib.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, 512*1024))
	if err != nil || len(out) == 0 {
		return nil
	}
	return out
}

func parseToUnicodeCMap(dec []byte, cmap map[string]string) {
	for _, blk := range reCMapBFCharBlk.FindAllSubmatch(dec, -1) {
		for _, pair := range reCMapHexPair.FindAllSubmatch(blk[1], -1) {
			k := strings.ToUpper(string(pair[1]))
			if v := decodeHexUTF16(string(pair[2])); v != "" {
				cmap[k] = v
			}
		}
	}
	for _, blk := range reCMapBFRangeBlk.FindAllSubmatch(dec, -1) {
		for _, m := range reCMapRangeLine.FindAllSubmatch(blk[1], -1) {
			startHex := string(m[1])
			endHex := string(m[2])
			startVal, err1 := strconv.ParseUint(startHex, 16, 32)
			endVal, err2 := strconv.ParseUint(endHex, 16, 32)
			if err1 != nil || err2 != nil || endVal < startVal || endVal-startVal > 2048 {
				continue
			}
			hexWidth := len(startHex)
			if len(m[3]) > 0 {
				dstBase, err := strconv.ParseUint(string(m[3]), 16, 32)
				if err != nil {
					continue
				}
				for code := startVal; code <= endVal; code++ {
					k := fmt.Sprintf("%0*X", hexWidth, code)
					r := rune(dstBase + (code - startVal))
					if unicode.IsPrint(r) {
						cmap[k] = string(r)
					}
				}
			} else if len(m[4]) > 0 {
				arrHex := regexp.MustCompile(`<([0-9A-Fa-f]+)>`).FindAllSubmatch(m[4], -1)
				for i, item := range arrHex {
					code := startVal + uint64(i)
					if code > endVal {
						break
					}
					k := fmt.Sprintf("%0*X", hexWidth, code)
					if v := decodeHexUTF16(string(item[1])); v != "" {
						cmap[k] = v
					}
				}
			}
		}
	}
}

func extractTextFromContentStream(cs []byte, cmap map[string]string, out *strings.Builder, byteLimit int) {
	blocks := rePDFTextBlock.FindAllSubmatch(cs, 80)
	for _, blk := range blocks {
		if out.Len() >= byteLimit {
			return
		}
		body := blk[1]

		// Process TJ arrays
		for _, arr := range rePDFTJArray.FindAllSubmatch(body, -1) {
			if out.Len() >= byteLimit {
				return
			}
			for _, tok := range rePDFToken.FindAll(arr[1], -1) {
				writeDecodedPDFToken(tok, cmap, out)
			}
			out.WriteByte(' ')
		}

		// Process single Tj / ' / " operators
		for _, m := range rePDFTjOp.FindAllSubmatch(body, -1) {
			if out.Len() >= byteLimit {
				return
			}
			writeDecodedPDFToken(m[1], cmap, out)
			out.WriteByte(' ')
		}
	}
}

func writeDecodedPDFToken(tok []byte, cmap map[string]string, out *strings.Builder) {
	if len(tok) < 2 {
		return
	}
	if tok[0] == '<' && tok[len(tok)-1] == '>' {
		hexStr := strings.ToUpper(strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, string(tok[1:len(tok)-1])))
		if len(hexStr) == 0 {
			return
		}
		// Try 4-hex (2-byte CID) CMap lookup first, then 2-hex (1-byte), then UTF-16BE / ASCII.
		if len(cmap) > 0 {
			if len(hexStr)%4 == 0 {
				matched := false
				var sb strings.Builder
				for i := 0; i < len(hexStr); i += 4 {
					if v, ok := cmap[hexStr[i:i+4]]; ok {
						sb.WriteString(v)
						matched = true
					}
				}
				if matched {
					out.WriteString(sb.String())
					return
				}
			}
			if len(hexStr)%2 == 0 {
				matched := false
				var sb strings.Builder
				for i := 0; i < len(hexStr); i += 2 {
					if v, ok := cmap[hexStr[i:i+2]]; ok {
						sb.WriteString(v)
						matched = true
					}
				}
				if matched {
					out.WriteString(sb.String())
					return
				}
			}
		}
		if s := decodeHexUTF16(hexStr); readableScore(s) > 0 {
			out.WriteString(s)
		}
		return
	}

	if tok[0] == '(' && tok[len(tok)-1] == ')' {
		unesc := unescapePDFString(tok[1 : len(tok)-1])
		// Check if parenthesized string contains 2-byte CID codes mapped in ToUnicode CMap.
		if len(cmap) > 0 && len(unesc) >= 2 && len(unesc)%2 == 0 {
			hexAll := strings.ToUpper(hex.EncodeToString(unesc))
			var sb strings.Builder
			hits := 0
			for i := 0; i < len(hexAll); i += 4 {
				if v, ok := cmap[hexAll[i:i+4]]; ok {
					sb.WriteString(v)
					hits++
				}
			}
			if hits > 0 && hits*2 >= len(hexAll)/4 {
				out.WriteString(sb.String())
				return
			}
		}
		if s := decodePDFBytes(unesc); s != "" {
			out.WriteString(s)
		}
	}
}

func decodePDFMetaString(tok []byte) string {
	if len(tok) < 2 {
		return ""
	}
	if tok[0] == '<' && tok[len(tok)-1] == '>' {
		hexStr := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, string(tok[1:len(tok)-1]))
		return decodeHexUTF16(hexStr)
	}
	if tok[0] == '(' && tok[len(tok)-1] == ')' {
		return decodePDFBytes(unescapePDFString(tok[1 : len(tok)-1]))
	}
	return ""
}

func decodeHexUTF16(hexStr string) string {
	if len(hexStr)%2 != 0 {
		hexStr += "0"
	}
	raw, err := hex.DecodeString(hexStr)
	if err != nil || len(raw) == 0 {
		return ""
	}
	// PDF ToUnicode CMap values and UTF-16BE hex strings are always big-endian UTF-16.
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		return decodeUTF16BE(raw[2:])
	}
	if len(raw)%2 == 0 {
		if s := decodeUTF16BE(raw); s != "" {
			return s
		}
	}
	return decodePDFBytes(raw)
}

func decodePDFBytes(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	// UTF-16BE with BOM
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		return decodeUTF16BE(raw[2:])
	}
	// UTF-16LE with BOM
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		return decodeUTF16LE(raw[2:])
	}
	// Pure UTF-8 / printable ASCII
	if utf8.Valid(raw) {
		var sb strings.Builder
		for _, r := range string(raw) {
			if unicode.IsPrint(r) || unicode.IsSpace(r) {
				sb.WriteRune(r)
			}
		}
		s := sb.String()
		if readableScore(s) > 0 {
			return s
		}
	}
	// Even-length UTF-16BE without BOM (common in ToUnicode CMap values like <AC00>)
	if len(raw)%2 == 0 {
		return decodeUTF16BE(raw)
	}
	return ""
}

func decodeUTF16BE(raw []byte) string {
	n := len(raw) / 2
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = uint16(raw[2*i])<<8 | uint16(raw[2*i+1])
	}
	runes := utf16.Decode(u16)
	var sb strings.Builder
	for _, r := range runes {
		if unicode.IsPrint(r) || unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func decodeUTF16LE(raw []byte) string {
	n := len(raw) / 2
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	runes := utf16.Decode(u16)
	var sb strings.Builder
	for _, r := range runes {
		if unicode.IsPrint(r) || unicode.IsSpace(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func unescapePDFString(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 >= len(b) {
			out = append(out, b[i])
			continue
		}
		i++
		switch b[i] {
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case '(', ')', '\\':
			out = append(out, b[i])
		default:
			// Octal escape \ddd
			if b[i] >= '0' && b[i] <= '7' {
				val := int(b[i] - '0')
				for k := 0; k < 2 && i+1 < len(b) && b[i+1] >= '0' && b[i+1] <= '7'; k++ {
					i++
					val = val*8 + int(b[i]-'0')
				}
				out = append(out, byte(val))
			} else {
				out = append(out, b[i])
			}
		}
	}
	return out
}

func readableScore(s string) int {
	score := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			score++
		}
	}
	return score
}
