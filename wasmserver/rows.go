package wasmserver

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rowframe"
)

// queryRows runs db.query and decodes the rows into dst as encoding/json
// would decode them from an array of objects. For slices of structs and
// maps the rows arrive as a binary frame, which takes a fraction of the
// time JSON does in a Wasm guest. Everything else takes the JSON path, and
// so does any single value that is not a plain string or number, so
// UnmarshalJSON methods and conversion errors behave the same.
func queryRows(dst any, sql string, params []any) error {
	target := reflect.ValueOf(dst)
	if target.Kind() != reflect.Pointer || target.IsNil() || target.Elem().Kind() != reflect.Slice {
		return Call("db.query", dbArgs(sql, params), dst)
	}
	slice := target.Elem()
	elem := slice.Type().Elem()
	isMap := elem == reflect.TypeFor[map[string]any]()
	var fields []rowField
	if !isMap {
		var ok bool
		if fields, ok = rowFields(elem); !ok {
			return Call("db.query", dbArgs(sql, params), dst)
		}
	}
	args := dbArgs(sql, params)
	args["raw"] = true
	payload, err := json.Marshal(args)
	if err != nil {
		return &Error{Code: "InvalidArgument", Message: err.Error()}
	}
	data, result, err := CallBinary("db.query", payload)
	if err != nil {
		return err
	}
	if data == nil { // a host without row frames, such as a test's
		if len(result) == 0 || string(result) == "null" {
			return nil
		}
		err = json.Unmarshal(result, dst)
	} else {
		var frame *rowframe.Frame
		if frame, err = rowframe.Parse(data); err == nil {
			if !frame.Fits(len(frame.Columns)) {
				err = rowframe.ErrInvalid
			} else if isMap {
				err = decodeMaps(slice, frame)
			} else {
				err = decodeStructs(slice, frame, fields)
			}
		}
	}
	if err != nil {
		return &Error{Code: "Internal", Message: fmt.Sprintf("decoding db.query result: %v", err)}
	}
	return nil
}

// rowField is a struct field a column can fill.
type rowField struct {
	name  string
	index int
	// kind is the field's kind, or a pointer's element kind, when cells can
	// be stored without encoding/json; else Invalid.
	kind    reflect.Kind
	pointer bool
	// unmarshaler: the field is not a pointer and has UnmarshalJSON.
	unmarshaler bool
}

var (
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// rowFields lists t's JSON fields, or reports false when t needs
// encoding/json: not a struct, decoding itself, or with embedded fields,
// tag options that change decoding, or names used twice.
func rowFields(t reflect.Type) ([]rowField, bool) {
	if t.Kind() != reflect.Struct || reflect.PointerTo(t).Implements(jsonUnmarshaler) || reflect.PointerTo(t).Implements(textUnmarshaler) {
		return nil, false
	}
	fields := make([]rowField, 0, t.NumField())
	seen := make(map[string]bool, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if f.Anonymous {
			return nil, false
		}
		if !f.IsExported() || tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if options != "" && options != "omitempty" && options != "omitzero" || strings.ContainsAny(name, "\\\"'` ") {
			return nil, false
		}
		if name == "" {
			name = f.Name
		}
		if seen[name] {
			return nil, false
		}
		seen[name] = true
		field := rowField{name: name, index: i}
		value := f.Type
		if value.Kind() == reflect.Pointer {
			field.pointer, value = true, value.Elem()
		}
		switch custom := reflect.PointerTo(value); {
		case custom.Implements(jsonUnmarshaler):
			field.unmarshaler = !field.pointer
		case custom.Implements(textUnmarshaler), value == reflect.TypeFor[json.Number]():
		default:
			switch value.Kind() {
			case reflect.String, reflect.Bool, reflect.Float64,
				reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				field.kind = value.Kind()
			}
		}
		fields = append(fields, field)
	}
	return fields, true
}

// fieldFor finds the field for a column as encoding/json does: by exact
// name, else the first that matches ignoring case.
func fieldFor(fields []rowField, column string) *rowField {
	for i := range fields {
		if fields[i].name == column {
			return &fields[i]
		}
	}
	for i := range fields {
		if strings.EqualFold(fields[i].name, column) {
			return &fields[i]
		}
	}
	return nil
}

func decodeStructs(slice reflect.Value, frame *rowframe.Frame, fields []rowField) error {
	plan := make([]*rowField, len(frame.Columns))
	for i, column := range frame.Columns {
		plan[i] = fieldFor(fields, column)
	}
	out := reflect.MakeSlice(slice.Type(), frame.Rows, frame.Rows)
	var failed error // like encoding/json, finish and report the first
	var cell rowframe.Cell
	for r := range frame.Rows {
		row := out.Index(r)
		for i, field := range plan {
			if err := frame.Next(&cell); err != nil {
				return err
			}
			if field == nil {
				continue
			}
			if err := setField(row.Field(field.index), field, &cell); err != nil {
				var wrongType *json.UnmarshalTypeError
				if !errors.As(err, &wrongType) {
					return fmt.Errorf("column %s: %w", frame.Columns[i], err)
				}
				if failed == nil {
					failed = fmt.Errorf("column %s: %w", frame.Columns[i], err)
				}
			}
		}
	}
	slice.Set(out)
	return failed
}

func setField(v reflect.Value, field *rowField, cell *rowframe.Cell) error {
	if cell.Kind == rowframe.Null && (field.pointer || field.kind != reflect.Invalid) {
		if field.pointer {
			v.SetZero()
		}
		return nil
	}
	target := v
	if field.pointer && field.kind != reflect.Invalid {
		target = reflect.New(v.Type().Elem()).Elem()
	}
	stored := false
	switch field.kind {
	case reflect.Invalid:
	case reflect.String:
		if stored = cell.Kind == rowframe.Text; stored {
			target.SetString(string(cell.Bytes))
		}
	case reflect.Bool:
		if stored = cell.Kind == rowframe.True || cell.Kind == rowframe.False; stored {
			target.SetBool(cell.Kind == rowframe.True)
		}
	case reflect.Float64:
		switch cell.Kind {
		case rowframe.Float:
			target.SetFloat(cell.Float)
			stored = true
		case rowframe.Int:
			target.SetFloat(float64(cell.Int))
			stored = true
		}
	default: // signed integers
		if stored = cell.Kind == rowframe.Int && !target.OverflowInt(cell.Int); stored {
			target.SetInt(cell.Int)
		}
	}
	if stored {
		if field.pointer {
			v.Set(target.Addr())
		}
		return nil
	}
	var scratch [32]byte
	encoded, err := appendCellJSON(scratch[:0], cell)
	if err != nil {
		return err
	}
	if field.unmarshaler {
		return v.Addr().Interface().(json.Unmarshaler).UnmarshalJSON(encoded)
	}
	return json.Unmarshal(encoded, v.Addr().Interface())
}

func appendCellJSON(buf []byte, cell *rowframe.Cell) ([]byte, error) {
	switch cell.Kind {
	case rowframe.Int:
		return strconv.AppendInt(buf, cell.Int, 10), nil
	case rowframe.True:
		return append(buf, "true"...), nil
	case rowframe.False:
		return append(buf, "false"...), nil
	case rowframe.Null:
		return append(buf, "null"...), nil
	}
	return json.Marshal(cellValue(cell))
}

// cellValue is what encoding/json stores in an any.
func cellValue(cell *rowframe.Cell) any {
	switch cell.Kind {
	case rowframe.Int:
		return float64(cell.Int)
	case rowframe.Float:
		return cell.Float
	case rowframe.False, rowframe.True:
		return cell.Kind == rowframe.True
	case rowframe.Null:
		return nil
	}
	return string(cell.Bytes)
}

func decodeMaps(slice reflect.Value, frame *rowframe.Frame) error {
	out := make([]map[string]any, frame.Rows)
	var cell rowframe.Cell
	for r := range out {
		row := make(map[string]any, len(frame.Columns))
		for _, column := range frame.Columns {
			if err := frame.Next(&cell); err != nil {
				return err
			}
			row[column] = cellValue(&cell)
		}
		out[r] = row
	}
	slice.Set(reflect.ValueOf(out).Convert(slice.Type()))
	return nil
}
