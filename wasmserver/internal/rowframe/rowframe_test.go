package rowframe

import "testing"

// A damaged frame gives an error, never a panic or a huge allocation.
func FuzzParse(f *testing.F) {
	f.Add([]byte("\x05\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00a\x00\x00\x00\x00\x02\x00\x00\x00\x03\x02\x00\x00\x00hi\x00"))
	f.Add([]byte("\x00\x00\x00\x00\x00\x00\x00\x00\xff\xff\xff\xff"))
	f.Fuzz(func(t *testing.T, data []byte) {
		frame, err := Parse(data)
		if err != nil {
			return
		}
		width := max(len(frame.Columns), 1)
		if !frame.Fits(width) {
			return
		}
		if frame.Rows*width > len(data) {
			t.Fatal(frame.Rows, width)
		}
		var cell Cell
		for range frame.Rows * width {
			if frame.Next(&cell) != nil {
				return
			}
		}
	})
}
