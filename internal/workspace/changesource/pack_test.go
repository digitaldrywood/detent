package changesource

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func testDeltaPack(t *testing.T, baseSize, resultSize uint64, count int) []byte {
	t.Helper()
	delta := binary.AppendUvarint(nil, baseSize)
	delta = binary.AppendUvarint(delta, resultSize)
	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	if _, err := zw.Write(delta); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	var pack bytes.Buffer
	pack.WriteString("PACK")
	_ = binary.Write(&pack, binary.BigEndian, uint32(2))
	_ = binary.Write(&pack, binary.BigEndian, uint32(count))
	for range count {
		size := uint64(len(delta))
		first := byte(6<<4) | byte(size&15)
		size >>= 4
		for size > 0 {
			pack.WriteByte(first | 128)
			first = byte(size & 127)
			size >>= 7
		}
		pack.WriteByte(first)
		pack.WriteByte(1)
		pack.Write(compressed.Bytes())
	}
	pack.Write(make([]byte, 20))
	return pack.Bytes()
}

func TestPackBudgetDeltaResults(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		baseSize   uint64
		resultSize uint64
		count      int
		wantErr    bool
	}{
		{
			name:       "multi-commit large file deltas exceeding 128MiB cumulative result pass",
			baseSize:   4 << 20,
			resultSize: 4 << 20,
			count:      64,
			wantErr:    false,
		},
		{
			name:       "single delta result exceeding MaxChangeDiffBytes is refused",
			baseSize:   1,
			resultSize: tracker.MaxChangeDiffBytes + 1,
			count:      1,
			wantErr:    true,
		},
		{
			name:       "cumulative delta results exceeding 2GiB budget are refused",
			baseSize:   64 << 20,
			resultSize: 64 << 20,
			count:      33,
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pack := testDeltaPack(t, tc.baseSize, tc.resultSize, tc.count)
			err := PackBudget(t.Context(), pack)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidSource) {
					t.Fatalf("PackBudget() error = %v, want ErrInvalidSource", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("PackBudget() error = %v, want nil", err)
			}
		})
	}
}
