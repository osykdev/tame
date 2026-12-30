package peek

import (
	"encoding/binary"
	"io"
	"os"
	"strings"
)

// extractHWPPrvText reads the embedded UTF-16LE "PrvText" preview stream from a legacy
// Hangul Word Processor (.hwp, OLE2 Compound File Binary Format) document in pure Go.
func extractHWPPrvText(absPath string, maxChars int) string {
	f, err := os.Open(absPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	// Read up to 2MB — enough for header, FAT, directory entries, mini-FAT, and PrvText stream.
	data, err := io.ReadAll(io.LimitReader(f, 2<<20))
	if err != nil || len(data) < 512 {
		return ""
	}

	// OLE2 CFBF magic signature: D0 CF 11 E0 A1 B1 1A E1
	oleMagic := [8]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	for i := 0; i < 8; i++ {
		if data[i] != oleMagic[i] {
			return ""
		}
	}

	sectorShift := binary.LittleEndian.Uint16(data[30:32])
	if sectorShift < 9 || sectorShift > 12 {
		return ""
	}
	sectorSize := 1 << sectorShift
	miniShift := binary.LittleEndian.Uint16(data[32:34])
	if miniShift == 0 || miniShift > sectorShift {
		miniShift = 6
	}
	miniSectorSize := 1 << miniShift

	firstDirSector := int(binary.LittleEndian.Uint32(data[48:52]))
	miniCutoff := uint32(binary.LittleEndian.Uint32(data[56:60]))
	firstMiniFATSector := int(binary.LittleEndian.Uint32(data[60:64]))

	// Build FAT from first 109 DIFAT entries in header (offsets 76..512).
	var fat []uint32
	for off := 76; off+4 <= 512; off += 4 {
		sec := binary.LittleEndian.Uint32(data[off : off+4])
		if sec == 0xFFFFFFFF || sec == 0xFFFFFFFE {
			continue
		}
		secOff := (int(sec) + 1) * sectorSize
		if secOff < 0 || secOff+sectorSize > len(data) {
			continue
		}
		for p := secOff; p+4 <= secOff+sectorSize; p += 4 {
			fat = append(fat, binary.LittleEndian.Uint32(data[p:p+4]))
		}
	}

	readChain := func(startSec int, maxBytes int) []byte {
		var out []byte
		seen := make(map[int]bool)
		sec := startSec
		for sec >= 0 && sec < len(fat) && !seen[sec] && len(out) < maxBytes {
			seen[sec] = true
			secOff := (sec + 1) * sectorSize
			if secOff < 0 || secOff+sectorSize > len(data) {
				break
			}
			out = append(out, data[secOff:secOff+sectorSize]...)
			next := fat[sec]
			if next >= 0xFFFFFFFA {
				break
			}
			sec = int(next)
		}
		return out
	}

	dirBytes := readChain(firstDirSector, 256*1024)
	if len(dirBytes) < 128 {
		return ""
	}

	// Root entry (index 0) provides the MiniStream container.
	rootStartSec := int(binary.LittleEndian.Uint32(dirBytes[116:120]))
	rootStreamSize := int(binary.LittleEndian.Uint32(dirBytes[120:124]))

	var prvStart int = -1
	var prvSize int
	for off := 0; off+128 <= len(dirBytes); off += 128 {
		entry := dirBytes[off : off+128]
		nameLen := int(binary.LittleEndian.Uint16(entry[64:66]))
		if nameLen < 2 || nameLen > 64 {
			continue
		}
		name := strings.TrimRight(decodeUTF16LE(entry[0:nameLen]), "\x00")
		if strings.EqualFold(name, "PrvText") {
			prvStart = int(binary.LittleEndian.Uint32(entry[116:120]))
			prvSize = int(binary.LittleEndian.Uint32(entry[120:124]))
			break
		}
	}
	if prvStart < 0 || prvSize <= 0 {
		return ""
	}
	if prvSize > 64*1024 {
		prvSize = 64 * 1024
	}

	var rawPrv []byte
	if uint32(prvSize) < miniCutoff && firstMiniFATSector >= 0 && firstMiniFATSector < len(fat) {
		miniFATBytes := readChain(firstMiniFATSector, 64*1024)
		miniFAT := make([]uint32, len(miniFATBytes)/4)
		for i := range miniFAT {
			miniFAT[i] = binary.LittleEndian.Uint32(miniFATBytes[4*i : 4*i+4])
		}
		miniStream := readChain(rootStartSec, min(rootStreamSize, 512*1024))
		seen := make(map[int]bool)
		sec := prvStart
		for sec >= 0 && sec < len(miniFAT) && !seen[sec] && len(rawPrv) < prvSize {
			seen[sec] = true
			mOff := sec * miniSectorSize
			if mOff < 0 || mOff+miniSectorSize > len(miniStream) {
				break
			}
			rawPrv = append(rawPrv, miniStream[mOff:mOff+miniSectorSize]...)
			next := miniFAT[sec]
			if next >= 0xFFFFFFFA {
				break
			}
			sec = int(next)
		}
	} else {
		rawPrv = readChain(prvStart, prvSize)
	}

	if len(rawPrv) > prvSize {
		rawPrv = rawPrv[:prvSize]
	}
	text := cleanSnippet(decodeUTF16LE(rawPrv))
	if readableScore(text) < 4 {
		return ""
	}
	return truncateRunes(text, maxChars)
}
