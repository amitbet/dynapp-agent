//go:build wasip1

// Command servicereturn is a raw service-mode guest whose dynapp_serve
// reports ready and then returns, which the agent must treat as a crash.
package main

import (
	"time"
	"unsafe"
)

//go:wasmimport dynapp host_call
func hostCall(op unsafe.Pointer, opLen uint32, args unsafe.Pointer, argsLen uint32) uint32

//go:wasmexport dynapp_serve
func serve() {
	op, args := []byte("service.ready"), []byte("{}")
	hostCall(unsafe.Pointer(&op[0]), uint32(len(op)), unsafe.Pointer(&args[0]), uint32(len(args)))
	time.Sleep(200 * time.Millisecond)
}

func main() {}
