package compression

import "bytes"

var signatures = []struct {
	name   string
	offset int
	magic  []byte
}{
	{"jpeg", 0, []byte{0xff, 0xd8, 0xff}},
	{"png", 0, []byte("\x89PNG\r\n\x1a\n")},
	{"gif", 0, []byte("GIF8")},
	{"webp", 8, []byte("WEBP")},
	{"mp4", 4, []byte("ftyp")},
	{"matroska", 0, []byte{0x1a, 0x45, 0xdf, 0xa3}},
	{"mp3", 0, []byte("ID3")},
	{"ogg", 0, []byte("OggS")},
	{"flac", 0, []byte("fLaC")},
	{"zip", 0, []byte("PK\x03\x04")},
	{"gzip", 0, []byte{0x1f, 0x8b}},
	{"zstd", 0, []byte{0x28, 0xb5, 0x2f, 0xfd}},
	{"bzip2", 0, []byte("BZh")},
	{"xz", 0, []byte("\xfd7zXZ\x00")},
	{"7z", 0, []byte("7z\xbc\xaf\x27\x1c")},
	{"rar", 0, []byte("Rar!\x1a\x07")},
}

func compressedFormat(data []byte) string {
	for _, s := range signatures {
		end := s.offset + len(s.magic)
		if len(data) >= end && bytes.Equal(data[s.offset:end], s.magic) {
			return s.name
		}
	}
	return ""
}
