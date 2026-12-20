//go:build wasip1

package wasmserver

import (
	"unsafe"

	"github.com/amitbet/dynapp-agent/wasmserver/internal/rt"
)

// DynApp Wasm server ABI v1; see shellagent/hosted/wasm_sandbox.go.

//go:wasmimport dynapp input_len
func inputLen() uint32

//go:wasmimport dynapp input_read
func inputRead(ptr unsafe.Pointer)

//go:wasmimport dynapp output_write
func outputWrite(ptr unsafe.Pointer, length uint32)

//go:wasmimport dynapp host_call
func hostCall(op unsafe.Pointer, opLen uint32, args unsafe.Pointer, argsLen uint32) uint32

//go:wasmimport dynapp host_reply
func hostReply(ptr unsafe.Pointer)

//go:wasmexport dynapp_call
func dynappCall() {
	input := make([]byte, inputLen())
	if len(input) > 0 {
		inputRead(unsafe.Pointer(&input[0]))
	}
	reply := dispatch(input)
	outputWrite(unsafe.Pointer(unsafe.SliceData(reply)), uint32(len(reply)))
}

func transport(op string, args []byte) []byte {
	if async := rt.Async(); async != nil {
		return async(op, args)
	}
	opBytes := []byte(op)
	length := hostCall(unsafe.Pointer(unsafe.SliceData(opBytes)), uint32(len(opBytes)),
		unsafe.Pointer(unsafe.SliceData(args)), uint32(len(args)))
	reply := make([]byte, length)
	if length > 0 {
		hostReply(unsafe.Pointer(&reply[0]))
	}
	return reply
}

// hosted reports whether host calls reach a real agent.
func hosted() bool { return true }
