package peek

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf16"
)

var reHTTPURL = regexp.MustCompile(`https?://[^\s<>"'\x00-\x1f]{3,240}`)

// noisyDownloadHosts are generic CDN/storage domains that are less informative than a referrer page URL.
var noisyDownloadHosts = []string{
	"googleusercontent.com",
	"cloudfront.net",
	"amazonaws.com",
	"akamaized.net",
	"fastly.net",
	"cdn.",
	"storage.googleapis.com",
	"objects.githubusercontent.com",
	"blob.core.windows.net",
}

// ParseWhereFromDomains extracts clean public hostnames (zero paths/queries/tokens)
// from a macOS com.apple.metadata:kMDItemWhereFroms plist payload (binary bplist00 or XML).
func ParseWhereFromDomains(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	urls := extractPlistStrings(raw)
	if len(urls) == 0 {
		// Fallback: scan printable ASCII URLs directly (handles any variant cleanly).
		for _, m := range reHTTPURL.FindAll(raw, 8) {
			urls = append(urls, string(m))
		}
	}

	var primary, fallback string
	seen := make(map[string]bool)
	for _, rawURL := range urls {
		host := cleanPublicHost(rawURL)
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		if isNoisyHost(host) {
			if fallback == "" {
				fallback = host
			}
			continue
		}
		if primary == "" {
			primary = host
		}
	}
	if primary != "" {
		return primary
	}
	return fallback
}

func cleanPublicHost(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	host = strings.TrimPrefix(host, "www.")
	// Skip localhost, private IPs, or malformed hosts without a dot.
	if host == "localhost" || !strings.Contains(host, ".") {
		return ""
	}
	if strings.HasPrefix(host, "127.") || strings.HasPrefix(host, "192.168.") || strings.HasPrefix(host, "10.") {
		return ""
	}
	return host
}

func isNoisyHost(host string) bool {
	for _, n := range noisyDownloadHosts {
		if strings.Contains(host, n) {
			return true
		}
	}
	return false
}

func extractPlistStrings(raw []byte) []string {
	if bytes.HasPrefix(raw, []byte("bplist00")) {
		return parseBinaryPlistStrings(raw)
	}
	if bytes.Contains(raw[:min(len(raw), 128)], []byte("<plist")) || bytes.Contains(raw[:min(len(raw), 128)], []byte("<?xml")) {
		return parseXMLPlistStrings(raw)
	}
	return nil
}

func parseXMLPlistStrings(raw []byte) []string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out []string
	inString := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, "string") {
				inString = true
			}
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "string") {
				inString = false
			}
		case xml.CharData:
			if inString {
				s := strings.TrimSpace(string(t))
				if s != "" {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// parseBinaryPlistStrings decodes string objects from an Apple bplist00 blob using pure Go.
func parseBinaryPlistStrings(raw []byte) []string {
	const trailerSize = 32
	if len(raw) < 8+trailerSize {
		return nil
	}
	trailer := raw[len(raw)-trailerSize:]
	offsetIntSize := int(trailer[6])
	numObjects := binary.BigEndian.Uint64(trailer[8:16])
	offsetTableOffset := binary.BigEndian.Uint64(trailer[24:32])

	if offsetIntSize < 1 || offsetIntSize > 8 || numObjects == 0 || numObjects > 128 {
		return nil
	}
	if offsetTableOffset >= uint64(len(raw)-trailerSize) {
		return nil
	}
	tableEnd := offsetTableOffset + numObjects*uint64(offsetIntSize)
	if tableEnd > uint64(len(raw)-trailerSize) {
		return nil
	}

	readBE := func(b []byte) uint64 {
		var v uint64
		for _, c := range b {
			v = (v << 8) | uint64(c)
		}
		return v
	}

	var out []string
	for i := uint64(0); i < numObjects; i++ {
		pos := offsetTableOffset + i*uint64(offsetIntSize)
		objOff := readBE(raw[pos : pos+uint64(offsetIntSize)])
		if objOff >= offsetTableOffset {
			continue
		}
		marker := raw[objOff]
		kind := marker & 0xF0
		if kind != 0x50 && kind != 0x60 {
			continue // Only ASCII (0x50) and UTF-16BE (0x60) strings
		}
		length := uint64(marker & 0x0F)
		dataOff := objOff + 1
		if length == 0x0F {
			if dataOff >= offsetTableOffset {
				continue
			}
			intMarker := raw[dataOff]
			if intMarker&0xF0 != 0x10 {
				continue
			}
			intBytes := uint64(1) << (intMarker & 0x0F)
			dataOff++
			if dataOff+intBytes > offsetTableOffset || intBytes > 8 {
				continue
			}
			length = readBE(raw[dataOff : dataOff+intBytes])
			dataOff += intBytes
		}
		if kind == 0x50 {
			if dataOff+length > offsetTableOffset || length > 4096 {
				continue
			}
			s := strings.TrimSpace(string(raw[dataOff : dataOff+length]))
			if s != "" {
				out = append(out, s)
			}
		} else {
			byteLen := length * 2
			if dataOff+byteLen > offsetTableOffset || byteLen > 8192 {
				continue
			}
			u16 := make([]uint16, length)
			for k := uint64(0); k < length; k++ {
				u16[k] = binary.BigEndian.Uint16(raw[dataOff+k*2 : dataOff+k*2+2])
			}
			s := strings.TrimSpace(string(utf16.Decode(u16)))
			if s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}
