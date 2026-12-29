package compression

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
)

const (
	Zstd = "zstd"
	Gzip = "gzip"
)

func ValidateEngine(engine string, level int) error {
	switch {
	case engine == Zstd && level >= 1 && level <= 22:
		return nil
	case engine == Gzip && level >= 1 && level <= 9:
		return nil
	}
	return invalid("unsupported engine %q with level %d (zstd: 1-22, gzip: 1-9)", engine, level)
}

func compress(data []byte, engine string, level int) ([]byte, error) {
	if err := ValidateEngine(engine, level); err != nil {
		return nil, err
	}
	if engine == Zstd {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)))
		if err != nil {
			return nil, err
		}
		defer enc.Close()
		return enc.EncodeAll(data, make([]byte, 0, len(data)/2)), nil
	}
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decompressor(r io.Reader) (io.ReadCloser, string, error) {
	br := bufio.NewReader(r)
	magic, err := br.Peek(4)
	if err != nil {
		return nil, "", fmt.Errorf("read chunk header: %w", err)
	}
	switch {
	case bytes.Equal(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		dec, err := zstd.NewReader(br)
		if err != nil {
			return nil, "", err
		}
		return dec.IOReadCloser(), Zstd, nil
	case magic[0] == 0x1f && magic[1] == 0x8b:
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, "", err
		}
		return zr, Gzip, nil
	}
	return nil, "", fmt.Errorf("unknown chunk format")
}
