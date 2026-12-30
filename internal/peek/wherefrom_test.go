package peek

import (
	"encoding/binary"
	"testing"
)

func TestParseWhereFromDomainsXMLPlistPrefersPublicOriginOverCDN(t *testing.T) {
	xmlBlob := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<array>
	<string>https://d1234.cloudfront.net/files/secret?token=abc123</string>
	<string>https://www.hometax.go.kr/websquare/websquare.html?user=secret</string>
</array>
</plist>`)

	got := ParseWhereFromDomains(xmlBlob)
	if got != "hometax.go.kr" {
		t.Fatalf("expected hometax.go.kr (preferred over CDN, zero path/query), got %q", got)
	}
}

func TestParseWhereFromDomainsBinaryPlist(t *testing.T) {
	// Construct a minimal valid bplist00 containing 1 ASCII string: "https://www.coupang.com/orders/999?key=tok"
	urlStr := "https://www.coupang.com/orders/999?key=tok"
	var buf []byte
	buf = append(buf, []byte("bplist00")...)
	objOff := uint8(len(buf))
	// ASCII string marker 0x5F + 1-byte int length (0x10, len)
	buf = append(buf, 0x5F, 0x10, byte(len(urlStr)))
	buf = append(buf, []byte(urlStr)...)
	offTableOff := uint64(len(buf))
	buf = append(buf, objOff)

	// 32-byte bplist00 trailer
	trailer := make([]byte, 32)
	trailer[6] = 1 // offsetIntSize
	trailer[7] = 1 // objectRefSize
	binary.BigEndian.PutUint64(trailer[8:16], 1)
	binary.BigEndian.PutUint64(trailer[24:32], offTableOff)
	buf = append(buf, trailer...)

	got := ParseWhereFromDomains(buf)
	if got != "coupang.com" {
		t.Fatalf("expected coupang.com from binary plist, got %q", got)
	}
}
