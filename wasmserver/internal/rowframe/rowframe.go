// Package rowframe reads the agent's binary query results (row frames;
// shellagent/hosted/db_frame.go defines them).
package rowframe

import (
	"encoding/binary"
	"errors"
	"math"
)

// Cell kinds.
const (
	Null  = 0
	Int   = 1
	Float = 2
	Text  = 3
	Blob  = 4
	Time  = 5
	False = 6
	True  = 7
)

var ErrInvalid = errors.New("invalid row frame")

// Frame is one page of rows. Read its cells row by row with Next.
type Frame struct {
	Cursor         int64
	Columns, Types []string
	Rows           int

	data []byte
}

// Cell is one value. Bytes (text, blobs, times) points into the frame.
type Cell struct {
	Kind  byte
	Int   int64
	Float float64
	Bytes []byte
}

func (f *Frame) u32() (int, bool) {
	if len(f.data) < 4 {
		return 0, false
	}
	n := binary.LittleEndian.Uint32(f.data)
	f.data = f.data[4:]
	return int(n), true
}

func (f *Frame) bytes() ([]byte, bool) {
	n, ok := f.u32()
	if !ok || n > len(f.data) {
		return nil, false
	}
	b := f.data[:n:n]
	f.data = f.data[n:]
	return b, true
}

// Parse reads a frame's header.
func Parse(data []byte) (*Frame, error) {
	if len(data) < 8 {
		return nil, ErrInvalid
	}
	f := &Frame{Cursor: int64(binary.LittleEndian.Uint64(data)), data: data[8:]}
	columns, ok := f.u32()
	if !ok || columns > len(f.data)/8 {
		return nil, ErrInvalid
	}
	f.Columns, f.Types = make([]string, columns), make([]string, columns)
	for i := range columns {
		name, ok1 := f.bytes()
		typ, ok2 := f.bytes()
		if !ok1 || !ok2 {
			return nil, ErrInvalid
		}
		f.Columns[i], f.Types[i] = string(name), string(typ)
	}
	if f.Rows, ok = f.u32(); !ok {
		return nil, ErrInvalid
	}
	return f, nil
}

// Fits reports whether the data left can hold Rows rows of width cells, so
// callers may allocate for them.
func (f *Frame) Fits(width int) bool {
	return width > 0 && f.Rows <= len(f.data)/width || f.Rows == 0
}

// Next reads the next cell.
func (f *Frame) Next(c *Cell) error {
	if len(f.data) == 0 {
		return ErrInvalid
	}
	c.Kind = f.data[0]
	f.data = f.data[1:]
	switch c.Kind {
	case Null, False, True:
		return nil
	case Int, Float:
		if len(f.data) < 8 {
			return ErrInvalid
		}
		bits := binary.LittleEndian.Uint64(f.data)
		f.data = f.data[8:]
		if c.Kind == Int {
			c.Int = int64(bits)
		} else {
			c.Float = math.Float64frombits(bits)
		}
		return nil
	case Text, Blob, Time:
		var ok bool
		if c.Bytes, ok = f.bytes(); ok {
			return nil
		}
	}
	return ErrInvalid
}
