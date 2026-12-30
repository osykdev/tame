//go:build darwin

package peek

import "golang.org/x/sys/unix"

const macOSWhereFromsAttr = "com.apple.metadata:kMDItemWhereFroms"

// extractWhereFromDomain reads macOS's download-origin xattr (kMDItemWhereFroms) and returns
// ONLY the clean public domain (e.g. "hometax.go.kr", "coupang.com") with zero URL paths/queries.
func extractWhereFromDomain(absPath string) string {
	sz, err := unix.Getxattr(absPath, macOSWhereFromsAttr, nil)
	if err != nil || sz <= 0 || sz > 64*1024 {
		return ""
	}
	buf := make([]byte, sz)
	n, err := unix.Getxattr(absPath, macOSWhereFromsAttr, buf)
	if err != nil || n <= 0 {
		return ""
	}
	return ParseWhereFromDomains(buf[:n])
}
