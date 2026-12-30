package peek

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"strings"
)

// extractImageMetadata reads only the lightweight image header + EXIF APP1 block (up to 64KB)
// to report image dimensions and whether it was captured by a real camera (EXIF Make/Model/Date),
// distinguishing camera photos from non-camera graphics, screenshots, and web banners.
func extractImageMetadata(absPath string, ext string) string {
	f, err := os.Open(absPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	head, err := io.ReadAll(io.LimitReader(f, 64*1024))
	if err != nil || len(head) < 16 {
		return ""
	}

	var w, h int
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(head)); err == nil {
		w, h = cfg.Width, cfg.Height
	}

	var makeStr, modelStr, dateStr string
	if strings.EqualFold(ext, ".jpg") || strings.EqualFold(ext, ".jpeg") {
		makeStr, modelStr, dateStr = parseJPEGExif(head)
	}

	var parts []string
	cam := strings.TrimSpace(strings.TrimSpace(makeStr) + " " + strings.TrimSpace(modelStr))
	if makeStr != "" && strings.HasPrefix(strings.ToLower(modelStr), strings.ToLower(makeStr)) {
		cam = strings.TrimSpace(modelStr)
	}
	if cam != "" {
		parts = append(parts, "camera photo ("+cam+")")
	} else {
		parts = append(parts, "image (non-camera/graphic)")
	}
	if w > 0 && h > 0 {
		parts = append(parts, fmt.Sprintf("%dx%d", w, h))
	}
	if dateStr != "" {
		parts = append(parts, "taken "+dateStr)
	}
	return strings.Join(parts, " · ")
}

// parseJPEGExif scans APP1 ("Exif\x00\x00") IFD0 for Make (0x010F), Model (0x0110), and DateTime (0x0132).
func parseJPEGExif(data []byte) (makeStr, modelStr, dateStr string) {
	exifIdx := bytes.Index(data, []byte("Exif\x00\x00"))
	if exifIdx < 0 || exifIdx+14 >= len(data) {
		return "", "", ""
	}
	tiff := data[exifIdx+6:]
	if len(tiff) < 8 {
		return "", "", ""
	}

	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return "", "", ""
	}

	if bo.Uint16(tiff[2:4]) != 0x002A {
		return "", "", ""
	}
	ifd0Off := int(bo.Uint32(tiff[4:8]))
	if ifd0Off < 8 || ifd0Off+2 > len(tiff) {
		return "", "", ""
	}

	numEntries := int(bo.Uint16(tiff[ifd0Off : ifd0Off+2]))
	for i := 0; i < numEntries; i++ {
		off := ifd0Off + 2 + i*12
		if off+12 > len(tiff) {
			break
		}
		tag := bo.Uint16(tiff[off : off+2])
		typ := bo.Uint16(tiff[off+2 : off+4])
		cnt := int(bo.Uint32(tiff[off+4 : off+8]))
		if typ != 2 || cnt <= 0 || cnt > 128 { // ASCII string
			continue
		}
		var raw []byte
		if cnt <= 4 {
			raw = tiff[off+8 : off+8+cnt]
		} else {
			valOff := int(bo.Uint32(tiff[off+8 : off+12]))
			if valOff < 0 || valOff+cnt > len(tiff) {
				continue
			}
			raw = tiff[valOff : valOff+cnt]
		}
		val := strings.TrimSpace(strings.TrimRight(string(raw), "\x00"))
		switch tag {
		case 0x010F:
			makeStr = val
		case 0x0110:
			modelStr = val
		case 0x0132:
			// Format "YYYY:MM:DD HH:MM:SS" -> "YYYY-MM-DD"
			if len(val) >= 10 {
				dateStr = strings.ReplaceAll(val[:10], ":", "-")
			}
		}
	}
	return makeStr, modelStr, dateStr
}
