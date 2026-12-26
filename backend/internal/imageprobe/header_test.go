package imageprobe

import (
	"encoding/binary"
	"errors"
	"testing"
)

func TestReadHeader(t *testing.T) {
	padded := func(prefix ...byte) []byte { return append(prefix, make([]byte, HeaderLen-len(prefix))...) }
	// A qcow2 that reads another file: a backing file, or its data in an external data file.
	backed := qcow2Header(117440512)[:HeaderLen]
	binary.BigEndian.PutUint64(backed[8:16], 0x200)
	external := qcow2Header(117440512)[:HeaderLen]
	binary.BigEndian.PutUint64(external[72:80], 1<<2)
	vdi := padded()
	copy(vdi[0x40:], []byte{0x7f, 0x10, 0xda, 0xbe})
	cases := []struct {
		name   string
		header []byte
		want   int64
		err    error
	}{
		{"qcow2", qcow2Header(117440512)[:HeaderLen], 117440512, nil},
		{"iso or raw", padded(0x33, 0xc0), 1 << 20, nil},
		{"gzip", padded(0x1f, 0x8b), 0, ErrUploadFormat},
		{"xz", padded(0xfd, '7', 'z', 'X', 'Z', 0x00), 0, ErrUploadFormat},
		{"zstd", padded(0x28, 0xb5, 0x2f, 0xfd), 0, ErrUploadFormat},
		{"bzip2", padded('B', 'Z', 'h'), 0, ErrUploadFormat},
		{"vmdk", padded('K', 'D', 'M', 'V'), 0, ErrUploadFormat},
		{"vhdx", padded('v', 'h', 'd', 'x', 'f', 'i', 'l', 'e'), 0, ErrUploadFormat},
		{"vhd", padded('c', 'o', 'n', 'e', 'c', 't', 'i', 'x'), 0, ErrUploadFormat},
		{"short file", []byte{1, 2, 3}, 3, nil},
		{"qcow2 with a backing file", backed, 0, ErrUploadFormat},
		{"qcow2 with an external data file", external, 0, ErrUploadFormat},
		{"qcow2 larger than any disk", qcow2Header(1 << 51)[:HeaderLen], 0, ErrUploadFormat},
		{"vdi", vdi, 0, ErrUploadFormat},
		{"vmdk descriptor", padded([]byte("# Disk DescriptorFile")...), 0, ErrUploadFormat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			size := int64(1 << 20)
			if tc.name == "short file" {
				size = 3
			}
			got, err := ReadHeader(tc.header, size)
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("got %d, %v; want %d, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
