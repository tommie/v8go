// Copyright 2019 Roger Chapman and the v8go contributors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package v8go

// #include <stdlib.h>
// #include "isolate.h"
import "C"

import (
	"io"
	"runtime/cgo"
	"strconv"
	"sync"
	"unsafe"
)

// PromiseRejectEvent is the kind of event passed to a
// [PromiseRejectedCallback]. The values mirror v8::PromiseRejectEvent.
//
// See also: https://v8.github.io/api/head/namespacev8.html
type PromiseRejectEvent uint8

const (
	// PromiseRejectWithNoHandler is sent when a promise is rejected, and
	// it has no rejection handler.
	PromiseRejectWithNoHandler PromiseRejectEvent = 0

	// PromiseHandlerAddedAfterReject is sent when a rejection handler is
	// added to a promise that has already been rejected. E.g., the
	// following sends a PromiseRejectWithNoHandler event, followed by a
	// PromiseHandlerAddedAfterReject event:
	//
	// 	Promise.reject("dummy").catch(e => {})
	PromiseHandlerAddedAfterReject PromiseRejectEvent = 1
)

func (e PromiseRejectEvent) String() string {
	switch e {
	case PromiseRejectWithNoHandler:
		return "PromiseRejectWithNoHandler"
	case PromiseHandlerAddedAfterReject:
		return "PromiseHandlerAddedAfterReject"
	default:
		return "PromiseRejectEvent(" + strconv.Itoa(int(e)) + ")"
	}
}

// Isolate is a JavaScript VM instance with its own heap and
// garbage collector. Most applications will create one isolate
// with many V8 contexts for execution.
type Isolate struct {
	ptr C.IsolatePtr

	cbMutex sync.RWMutex
	cbSeq   int
	cbs     map[int]FunctionCallbackWithError

	// promiseRejectedCallback is called from goPromiseRejectedCallback.
	promiseRejectedCallback PromiseRejectedCallback

	null      *Value
	undefined *Value

	// fatalErrorHandlerHandle and oomErrorHandlerHandle are the cgo handles
	// of the Go handlers installed via WithFatalErrorHandler and
	// WithOOMErrorHandler, or 0.
	fatalErrorHandlerHandle uintptr
	oomErrorHandlerHandle   uintptr
}

// HeapStatistics represents V8 isolate heap statistics
type HeapStatistics struct {
	TotalHeapSize            uint64
	TotalHeapSizeExecutable  uint64
	TotalPhysicalSize        uint64
	TotalAvailableSize       uint64
	UsedHeapSize             uint64
	HeapSizeLimit            uint64
	MallocedMemory           uint64
	ExternalMemory           uint64
	PeakMallocedMemory       uint64
	NumberOfNativeContexts   uint64
	NumberOfDetachedContexts uint64
}

type resourceConstraints struct {
	InitialHeapSizeInBytes uint64
	MaxHeapSizeInBytes     uint64
}

// IsolateOption configures an Isolate on creation.
type IsolateOption func(*isolateConfig)

// isolateConfig holds the configuration for creating an isolate.
type isolateConfig struct {
	resourceConstraints *resourceConstraints
	exceptionMessages   bool
	fatalErrorHandler   func(location, message string)
	oomErrorHandler     func(location string, isHeapOOM bool, detail string)
}

// WithExceptionMessages makes errors from JavaScript exceptions include
// details, such as the stack frames, returned by JSError.ExceptionMessage.
// This costs time and memory on every error, so it's off by default.
func WithExceptionMessages() IsolateOption {
	return func(config *isolateConfig) {
		config.exceptionMessages = true
	}
}

// WithFatalErrorHandler installs a callback invoked when V8 hits a fatal
// error. V8 ends the process after the callback returns; the callback runs
// synchronously inside V8, must not touch V8 state, and must not panic. Use
// it for logging and metrics only.
func WithFatalErrorHandler(cb func(location, message string)) IsolateOption {
	return func(config *isolateConfig) {
		config.fatalErrorHandler = cb
	}
}

// WithOOMErrorHandler installs a callback invoked when V8 hits a fatal
// out-of-memory condition. Like WithFatalErrorHandler, it runs on the fatal
// path before V8 ends the process, and must not touch V8 state. Use it for
// logging and metrics only.
func WithOOMErrorHandler(cb func(location string, isHeapOOM bool, detail string)) IsolateOption {
	return func(config *isolateConfig) {
		config.oomErrorHandler = cb
	}
}

// WithResourceConstraints sets memory constraints for the isolate.
//
// When any isolate reaches its heap limit, v8go terminates the running
// script instead of letting V8 end the process. The returned error then
// matches ErrHeapLimitReached, and the isolate can be used again.
func WithResourceConstraints(initialHeapSizeInBytes, maxHeapSizeInBytes uint64) IsolateOption {
	return func(config *isolateConfig) {
		config.resourceConstraints = &resourceConstraints{
			InitialHeapSizeInBytes: initialHeapSizeInBytes,
			MaxHeapSizeInBytes:     maxHeapSizeInBytes,
		}
	}
}

// NewIsolate creates a new V8 isolate with the provided options.
// Only one thread may access a given isolate at a time, but different
// threads may access different isolates simultaneously.
// When an isolate is no longer used its resources should be freed
// by calling iso.Dispose().
// An *Isolate can be used as a v8go.ContextOption to create a new
// Context, rather than creating a new default Isolate.
func NewIsolate(opts ...IsolateOption) *Isolate {
	initializeIfNecessary()

	config := &isolateConfig{}
	for _, opt := range opts {
		opt(config)
	}

	var cConstraints C.IsolateConstraintsPtr
	var fatalHandle, oomHandle cgo.Handle
	if config.resourceConstraints != nil {
		c := &C.IsolateConstraints{
			initial_heap_size_in_bytes: C.size_t(config.resourceConstraints.InitialHeapSizeInBytes),
			maximum_heap_size_in_bytes: C.size_t(config.resourceConstraints.MaxHeapSizeInBytes),
		}
		if config.fatalErrorHandler != nil {
			fatalHandle = cgo.NewHandle(config.fatalErrorHandler)
			c.fatal_error_handler = C.uintptr_t(fatalHandle)
		}
		if config.oomErrorHandler != nil {
			oomHandle = cgo.NewHandle(config.oomErrorHandler)
			c.oom_error_handler = C.uintptr_t(oomHandle)
		}
		cConstraints = c
	}

	iso := &Isolate{
		ptr: C.NewIsolate(cConstraints),
		cbs: make(map[int]FunctionCallbackWithError),

		fatalErrorHandlerHandle: uintptr(fatalHandle),
		oomErrorHandlerHandle:   uintptr(oomHandle),
	}
	if config.exceptionMessages {
		C.IsolateSetExceptionMessages(iso.ptr, 1)
	}
	iso.null = newValueNull(iso)
	iso.undefined = newValueUndefined(iso)
	return iso
}

// TerminateExecution terminates forcefully the current thread
// of JavaScript execution in the given isolate.
func (i *Isolate) TerminateExecution() {
	C.IsolateTerminateExecution(i.ptr)
}

// IsExecutionTerminating returns whether V8 is currently terminating
// Javascript execution. If true, there are still JavaScript frames
// on the stack and the termination exception is still active.
func (i *Isolate) IsExecutionTerminating() bool {
	return C.IsolateIsExecutionTerminating(i.ptr) == 1
}

type CompileOptions struct {
	CachedData *CompilerCachedData

	Mode CompileMode
}

// CompileUnboundScript will create an UnboundScript (i.e. context-indepdent)
// using the provided source JavaScript, origin (a.k.a. filename), and options.
// If options contain a non-null CachedData, compilation of the script will use
// that code cache.
// error will be of type `JSError` if not nil.
func (i *Isolate) CompileUnboundScript(
	source, origin string,
	opts CompileOptions,
) (*UnboundScript, error) {
	cSource := C.CString(source)
	cOrigin := C.CString(origin)
	defer C.free(unsafe.Pointer(cSource))
	defer C.free(unsafe.Pointer(cOrigin))

	var cOptions C.CompileOptions
	if opts.CachedData != nil {
		if opts.Mode != 0 {
			panic("On CompileOptions, Mode and CachedData can't both be set")
		}
		cOptions.compileOption = C.ScriptCompilerConsumeCodeCache
		cOptions.cachedData = C.ScriptCompilerCachedData{
			data:   (*C.uchar)(unsafe.Pointer(&opts.CachedData.Bytes[0])),
			length: C.int(len(opts.CachedData.Bytes)),
		}
	} else {
		cOptions.compileOption = C.int(opts.Mode)
	}

	rtn := C.IsolateCompileUnboundScript(i.ptr, cSource, cOrigin, cOptions)
	if rtn.ptr == nil {
		return nil, newJSError(rtn.error)
	}
	if opts.CachedData != nil {
		opts.CachedData.Rejected = int(rtn.cachedDataRejected) == 1
	}
	return &UnboundScript{
		ptr: rtn.ptr,
		iso: i,
	}, nil
}

// GetHeapStatistics returns heap statistics for an isolate.
func (i *Isolate) GetHeapStatistics() HeapStatistics {
	hs := C.IsolationGetHeapStatistics(i.ptr)

	return HeapStatistics{
		TotalHeapSize:            uint64(hs.total_heap_size),
		TotalHeapSizeExecutable:  uint64(hs.total_heap_size_executable),
		TotalPhysicalSize:        uint64(hs.total_physical_size),
		TotalAvailableSize:       uint64(hs.total_available_size),
		UsedHeapSize:             uint64(hs.used_heap_size),
		HeapSizeLimit:            uint64(hs.heap_size_limit),
		MallocedMemory:           uint64(hs.malloced_memory),
		ExternalMemory:           uint64(hs.external_memory),
		PeakMallocedMemory:       uint64(hs.peak_malloced_memory),
		NumberOfNativeContexts:   uint64(hs.number_of_native_contexts),
		NumberOfDetachedContexts: uint64(hs.number_of_detached_contexts),
	}
}

// LowMemoryNotification tells V8 that the system is running low on
// memory. V8 then performs a full garbage collection, and frees other
// memory it can, e.g. caches.
func (i *Isolate) LowMemoryNotification() {
	C.IsolateLowMemoryNotification(i.ptr)
}

// WriteHeapSnapshot takes a snapshot of the JavaScript heap and writes it
// to w, in the JSON format that Chrome DevTools can load (".heapsnapshot"
// files). Comparing snapshots taken at different times is useful for
// finding memory leaks. V8 performs a full garbage collection before
// taking the snapshot.
//
// The isolate is locked while the snapshot is written. The returned
// error is the first error returned by w.
func (i *Isolate) WriteHeapSnapshot(w io.Writer) error {
	hw := heapSnapshotWriter{w: w}
	h := cgo.NewHandle(&hw)
	defer h.Delete()

	C.IsolateWriteHeapSnapshot(i.ptr, C.uintptr_t(h))
	return hw.err
}

// heapSnapshotWriter is the state of a WriteHeapSnapshot call.
type heapSnapshotWriter struct {
	w   io.Writer
	err error
}

// goWriteHeapSnapshotChunk is called by C code for each chunk of a heap
// snapshot. writerRef is a [cgo.Handle] of a *heapSnapshotWriter. It
// returns zero to abort the snapshot.
//
//export goWriteHeapSnapshotChunk
func goWriteHeapSnapshotChunk(writerRef C.uintptr_t, data *C.char, size C.int) C.int {
	hw := cgo.Handle(writerRef).Value().(*heapSnapshotWriter)

	// io.Writer implementations must not retain the slice, so it can
	// refer to the C memory.
	n, err := hw.w.Write(unsafe.Slice((*byte)(unsafe.Pointer(data)), int(size)))
	if err == nil && n < int(size) {
		err = io.ErrShortWrite
	}
	if err != nil {
		hw.err = err
		return 0
	}
	return 1
}

// Dispose will dispose the Isolate VM; subsequent calls will panic.
func (i *Isolate) Dispose() {
	if i.ptr == nil {
		return
	}
	if i.fatalErrorHandlerHandle != 0 {
		cgo.Handle(i.fatalErrorHandlerHandle).Delete()
		i.fatalErrorHandlerHandle = 0
	}
	if i.oomErrorHandlerHandle != 0 {
		cgo.Handle(i.oomErrorHandlerHandle).Delete()
		i.oomErrorHandlerHandle = 0
	}
	C.IsolateDispose(i.ptr)
	i.ptr = nil
}

//export goFatalError
func goFatalError(handle C.uintptr_t, location *C.char, message *C.char) {
	defer func() {
		// The callback runs on the fatal path; never panic through cgo.
		_ = recover()
	}()
	cb, ok := cgo.Handle(handle).Value().(func(location, message string))
	if !ok {
		return
	}
	cb(C.GoString(location), C.GoString(message))
}

//export goOOMError
func goOOMError(handle C.uintptr_t, location *C.char, isHeapOOM C.int, detail *C.char) {
	defer func() {
		// The callback runs on the fatal path; never panic through cgo.
		_ = recover()
	}()
	cb, ok := cgo.Handle(handle).Value().(func(location string, isHeapOOM bool, detail string))
	if !ok {
		return
	}
	cb(C.GoString(location), isHeapOOM != 0, C.GoString(detail))
}

// ThrowException schedules an exception to be thrown when returning to
// JavaScript. When an exception has been scheduled it is illegal to invoke
// any JavaScript operation; the caller must return immediately and only after
// the exception has been handled does it become legal to invoke JavaScript operations.
func (i *Isolate) ThrowException(value *Value) *Value {
	if i.ptr == nil {
		panic("Isolate has been disposed")
	}
	return &Value{
		ptr: C.IsolateThrowException(i.ptr, value.ptr),
	}
}

// Deprecated: use `iso.Dispose()`.
func (i *Isolate) Close() {
	i.Dispose()
}

func (i *Isolate) apply(opts *contextOptions) {
	opts.iso = i
}

func (i *Isolate) registerCallback(cb FunctionCallbackWithError) int {
	i.cbMutex.Lock()
	i.cbSeq++
	ref := i.cbSeq
	i.cbs[ref] = cb
	i.cbMutex.Unlock()
	return ref
}

func (i *Isolate) getCallback(ref int) FunctionCallbackWithError {
	i.cbMutex.RLock()
	defer i.cbMutex.RUnlock()
	return i.cbs[ref]
}

// PromiseRejectMessage is passed to a [PromiseRejectedCallback]. The fields
// reflect v8::PromiseRejectMessage.
//
// See also: https://v8.github.io/api/head/classv8_1_1PromiseRejectMessage.html
type PromiseRejectMessage struct {
	// Context is the context the promise was created in.
	Context *Context
	Promise *Promise
	Event   PromiseRejectEvent
	// Value is the rejection value. It is nil for
	// PromiseHandlerAddedAfterReject.
	Value *Value
}

// PromiseRejectedCallback is called with promise rejection events. See
// [Isolate.SetPromiseRejectedCallback].
type PromiseRejectedCallback func(PromiseRejectMessage)

// SetPromiseRejectedCallback sets the callback to be called for promise
// rejection events. This includes rejections that happen while V8 runs
// microtasks after a script has finished. A nil callback removes it. An
// Isolate has at most one callback, so this replaces any previous one.
//
// The callback runs synchronously inside V8, and must not run JavaScript
// in the context of the promise.
//
// The callback is not called for promises created in a closed Context,
// since their values can't be tracked. This can happen if a closed
// context's promise is still reachable from another context.
func (i *Isolate) SetPromiseRejectedCallback(cb PromiseRejectedCallback) {
	if i.ptr == nil {
		panic("Isolate has been disposed")
	}
	i.promiseRejectedCallback = cb
	C.IsolateSetPromiseRejectedCallback(i.ptr, C.bool(cb != nil))
}

// goPromiseRejectedCallback is the V8 promise reject callback set by
// SetPromiseRejectedCallback. value is nil if the event has no value.
//
//export goPromiseRejectedCallback
func goPromiseRejectedCallback(ctxref int, event C.int, promise C.ValuePtr, value C.ValuePtr) {
	ctx := getContext(ctxref)
	cb := ctx.iso.promiseRejectedCallback
	if cb == nil {
		return
	}

	msg := PromiseRejectMessage{
		Context: ctx,
		Promise: &Promise{&Object{&Value{ptr: promise, ctx: ctx}}},
		Event:   PromiseRejectEvent(event),
	}
	if value != nil {
		msg.Value = &Value{ptr: value, ctx: ctx}
	}
	cb(msg)
}
