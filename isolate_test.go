// Copyright 2019 Roger Chapman and the v8go contributors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package v8go_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	v8 "github.com/tommie/v8go"
)

func TestIsolateTerminateExecution(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	if iso.IsExecutionTerminating() {
		t.Error("expected no execution to be terminating")
	}

	var terminating bool
	fooFn := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
		loop, _ := info.Args()[0].AsFunction()
		go func() {
			iso.TerminateExecution()
		}()
		loop.Call(v8.Undefined(iso))

		terminating = iso.IsExecutionTerminating()
		return nil
	})

	global := v8.NewObjectTemplate(iso)
	global.Set("foo", fooFn)

	ctx := v8.NewContext(iso, global)
	defer ctx.Close()

	script := `function loop() { while (true) { } }; foo(loop);`
	_, e := ctx.RunScript(script, "forever.js")
	if e == nil || !strings.HasPrefix(e.Error(), "ExecutionTerminated") {
		t.Errorf("unexpected error: %v", e)
	}
	if errors.Is(e, v8.ErrHeapLimitReached) {
		t.Errorf("error matched ErrHeapLimitReached: %v", e)
	}

	if !terminating {
		t.Error("expected execution to have been terminating in function")
	}
}

func TestIsolateCompileUnboundScript(t *testing.T) {
	s := "function foo() { return 'bar'; }; foo()"

	i1 := v8.NewIsolate()
	defer i1.Dispose()
	c1 := v8.NewContext(i1)
	defer c1.Close()

	_, err := i1.CompileUnboundScript("invalid js", "filename", v8.CompileOptions{})
	if err == nil {
		t.Fatal("expected error")
	}

	us, err := i1.CompileUnboundScript(s, "script.js", v8.CompileOptions{Mode: v8.CompileModeEager})
	fatalIf(t, err)

	val, err := us.Run(c1)
	fatalIf(t, err)
	if val.String() != "bar" {
		t.Fatalf("invalid value returned, expected bar got %v", val)
	}

	cachedData := us.CreateCodeCache()

	i2 := v8.NewIsolate()
	defer i2.Dispose()
	c2 := v8.NewContext(i2)
	defer c2.Close()

	opts := v8.CompileOptions{CachedData: cachedData}
	usWithCachedData, err := i2.CompileUnboundScript(s, "script.js", opts)
	fatalIf(t, err)
	if usWithCachedData == nil {
		t.Fatal("expected unbound script from cached data not to be nil")
	}
	if opts.CachedData.Rejected {
		t.Fatal("expected cached data to be used, not rejected")
	}

	val, err = usWithCachedData.Run(c2)
	fatalIf(t, err)
	if val.String() != "bar" {
		t.Fatalf("invalid value returned, expected bar got %v", val)
	}
}

func TestIsolateCompileUnboundScript_CachedDataRejected(t *testing.T) {
	s := "function foo() { return 'bar'; }; foo()"
	iso := v8.NewIsolate()
	defer iso.Dispose()

	// Try to compile an unbound script using cached data that does not match this source
	opts := v8.CompileOptions{CachedData: &v8.CompilerCachedData{Bytes: []byte("Math.sqrt(4)")}}
	us, err := iso.CompileUnboundScript(s, "script.js", opts)
	fatalIf(t, err)
	if !opts.CachedData.Rejected {
		t.Error("expected cached data to be rejected")
	}

	ctx := v8.NewContext(iso)
	defer ctx.Close()

	// Verify that unbound script is still compiled and able to be used
	val, err := us.Run(ctx)
	fatalIf(t, err)
	if val.String() != "bar" {
		t.Errorf("invalid value returned, expected bar got %v", val)
	}
}

func TestIsolateCompileUnboundScript_InvalidOptions(t *testing.T) {
	iso := v8.NewIsolate()
	defer iso.Dispose()

	opts := v8.CompileOptions{
		CachedData: &v8.CompilerCachedData{Bytes: []byte("unused")},
		Mode:       v8.CompileModeEager,
	}
	panicErr := recoverPanic(func() { iso.CompileUnboundScript("console.log(1)", "script.js", opts) })
	if panicErr == nil {
		t.Error("expected panic")
	}
	if panicErr != "On CompileOptions, Mode and CachedData can't both be set" {
		t.Errorf("unexpected panic: %v\n", panicErr)
	}
}

func TestIsolateGetHeapStatistics(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx1 := v8.NewContext(iso)
	defer ctx1.Close()
	ctx2 := v8.NewContext(iso)
	defer ctx2.Close()

	hs := iso.GetHeapStatistics()

	if hs.NumberOfNativeContexts != 3 {
		t.Error("expect NumberOfNativeContexts return 3, got", hs.NumberOfNativeContexts)
	}

	if hs.NumberOfDetachedContexts != 0 {
		t.Error("expect NumberOfDetachedContexts return 0, got", hs.NumberOfDetachedContexts)
	}
}

func TestIsolateLowMemoryNotification(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	iso.LowMemoryNotification()
}

func TestIsolateWriteHeapSnapshot(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	if _, err := ctx.RunScript("class HeapSnapshotMarker {}; globalThis.marker = new HeapSnapshotMarker();", "main.js"); err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	var buf bytes.Buffer
	if err := iso.WriteHeapSnapshot(&buf); err != nil {
		t.Fatalf("WriteHeapSnapshot failed: %v", err)
	}

	// The format Chrome DevTools reads.
	var snapshot struct {
		Snapshot struct {
			Meta struct {
				NodeFields []string `json:"node_fields"`
			} `json:"meta"`
			NodeCount int `json:"node_count"`
		} `json:"snapshot"`
		Nodes   []int    `json:"nodes"`
		Strings []string `json:"strings"`
	}
	if err := json.Unmarshal(buf.Bytes(), &snapshot); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	if nf := len(snapshot.Snapshot.Meta.NodeFields); nf == 0 || snapshot.Snapshot.NodeCount*nf != len(snapshot.Nodes) {
		t.Errorf("got %d nodes with %d fields, want %d values", snapshot.Snapshot.NodeCount, nf, len(snapshot.Nodes))
	}
	found := false
	for _, s := range snapshot.Strings {
		if s == "HeapSnapshotMarker" {
			found = true
			break
		}
	}
	if !found {
		t.Error("HeapSnapshotMarker not found in snapshot strings")
	}
}

func TestIsolateWriteHeapSnapshot_WriterError(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()

	wantErr := errors.New("write failed")
	w := &failingWriter{err: wantErr}
	if err := iso.WriteHeapSnapshot(w); !errors.Is(err, wantErr) {
		t.Errorf("WriteHeapSnapshot error: got %v, want %v", err, wantErr)
	}
	if w.calls != 1 {
		t.Errorf("Write calls: got %d, want 1", w.calls)
	}
}

// failingWriter is an io.Writer that always fails.
type failingWriter struct {
	err   error
	calls int
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.calls++
	return 0, w.err
}

func TestCallbackRegistry(t *testing.T) {
	t.Parallel()

	iso := v8.NewIsolate()
	defer iso.Dispose()
	cb := func(*v8.FunctionCallbackInfo) (*v8.Value, error) { return nil, nil }

	cb0 := iso.GetCallback(0)
	if cb0 != nil {
		t.Error("expected callback function to be <nil>")
	}
	ref1 := iso.RegisterCallback(cb)
	if ref1 != 1 {
		t.Errorf("expected callback ref == 1, got %d", ref1)
	}
	cb1 := iso.GetCallback(1)
	if fmt.Sprintf("%p", cb1) != fmt.Sprintf("%p", cb) {
		t.Errorf("unexpected callback function; want %p, got %p", cb, cb1)
	}
}

func TestIsolateDispose(t *testing.T) {
	t.Parallel()

	iso := v8.NewIsolate()
	if iso.GetHeapStatistics().TotalHeapSize == 0 {
		t.Error("Isolate incorrectly allocated")
	}

	iso.Dispose()
	// noop when called multiple times
	iso.Dispose()
	// deprecated
	iso.Close()

	if iso.GetHeapStatistics().TotalHeapSize != 0 {
		t.Error("Isolate not disposed correctly")
	}
}

func TestIsolateThrowException(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()

	strErr, _ := v8.NewValue(iso, "some type error")

	throwError := func(val *v8.Value) {
		v := iso.ThrowException(val)

		if !v.IsNullOrUndefined() {
			t.Error("expected result to be null or undefined")
		}
	}

	// Function that throws a simple string error from within the function. It is meant
	// to emulate when an error is returned within Go.
	fn := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
		throwError(strErr)

		return nil
	})

	// Function that is passed a TypeError from JavaScript.
	fn2 := v8.NewFunctionTemplate(iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
		typeErr := info.Args()[0]

		throwError(typeErr)

		return nil
	})

	global := v8.NewObjectTemplate(iso)
	global.Set("foo", fn)
	global.Set("foo2", fn2)

	ctx := v8.NewContext(iso, global)

	_, e := ctx.RunScript("foo()", "foo.js")

	if e.Error() != "some type error" {
		t.Errorf("expected \"some type error\" error but got: %v", e)
	}

	_, e = ctx.RunScript("foo2(new TypeError('this is a test'))", "foo.js")

	if e.Error() != "TypeError: this is a test" {
		t.Errorf("expected \"TypeError: this is a test\" error but got: %v", e)
	}

	ctx.Close()
	iso.Dispose()
	if recoverPanic(func() { iso.ThrowException(strErr) }) == nil {
		t.Error("expected panic")
	}
}

func TestIsolateSetPromiseRejectedCallback(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	var events []v8.PromiseRejectEvent
	var lastValue *v8.Value

	iso.SetPromiseRejectedCallback(func(msg v8.PromiseRejectMessage) {
		if msg.Context != ctx {
			t.Errorf("Context: got %p, want %p", msg.Context, ctx)
		}
		if msg.Promise == nil {
			t.Error("Promise: got nil")
		}
		events = append(events, msg.Event)
		lastValue = msg.Value
	})

	_, err := ctx.RunScript("Promise.reject('value')", "")
	fatalIf(t, err)

	want := []v8.PromiseRejectEvent{v8.PromiseRejectWithNoHandler}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("Unexpected events. Want: %v. Got: %v", want, events)
	}
	if lastValue == nil || lastValue.String() != "value" {
		t.Errorf("Unexpected value. Want 'value', got: %v", lastValue)
	}

	events = nil
	_, err = ctx.RunScript("Promise.reject('value').catch(err => { /* ignore */ })", "")
	fatalIf(t, err)

	want = []v8.PromiseRejectEvent{v8.PromiseRejectWithNoHandler, v8.PromiseHandlerAddedAfterReject}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("Unexpected events. Want: %v. Got: %v", want, events)
	}
	if lastValue != nil {
		t.Errorf("Unexpected value for %v. Want nil, got: %v", v8.PromiseHandlerAddedAfterReject, lastValue)
	}

}

func TestIsolateSetPromiseRejectedCallback_Replace(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	var first, second int
	iso.SetPromiseRejectedCallback(func(v8.PromiseRejectMessage) { first++ })
	iso.SetPromiseRejectedCallback(func(v8.PromiseRejectMessage) { second++ })

	_, err := ctx.RunScript("Promise.reject('value')", "")
	fatalIf(t, err)
	if first != 0 || second != 1 {
		t.Errorf("After replacing: got calls %d, %d, want 0, 1", first, second)
	}

	iso.SetPromiseRejectedCallback(nil)

	_, err = ctx.RunScript("Promise.reject('value')", "")
	fatalIf(t, err)
	if first != 0 || second != 1 {
		t.Errorf("After clearing: got calls %d, %d, want 0, 1", first, second)
	}
}

func TestIsolateSetPromiseRejectedCallback_ClosedContext(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	defer iso.Dispose()
	closedCtx := v8.NewContext(iso)
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	var events []v8.PromiseRejectEvent
	iso.SetPromiseRejectedCallback(func(msg v8.PromiseRejectMessage) {
		events = append(events, msg.Event)
	})

	// The reject function keeps the promise, and its creation context,
	// alive after closedCtx is closed.
	reject, err := closedCtx.RunScript("let r; new Promise((_, rej) => { r = rej }); r", "")
	fatalIf(t, err)
	fatalIf(t, ctx.Global().Set("reject", reject))
	closedCtx.Close()

	_, err = ctx.RunScript("reject('value')", "")
	fatalIf(t, err)
	if len(events) != 0 {
		t.Errorf("Got events %v, want none", events)
	}

	// Promises in open contexts are still reported.
	_, err = ctx.RunScript("Promise.reject('value')", "")
	fatalIf(t, err)
	if want := []v8.PromiseRejectEvent{v8.PromiseRejectWithNoHandler}; !reflect.DeepEqual(events, want) {
		t.Errorf("Got events %v, want %v", events, want)
	}
}

func TestIsolateSetPromiseRejectedCallback_Disposed(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate()
	iso.Dispose()

	if recoverPanic(func() { iso.SetPromiseRejectedCallback(nil) }) == nil {
		t.Error("Got no panic, want one")
	}
}

func BenchmarkIsolateInitialization(b *testing.B) {
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		vm := v8.NewIsolate()
		vm.Close() // force disposal of the VM
	}
}

func BenchmarkIsolateInitAndRun(b *testing.B) {
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		vm := v8.NewIsolate()
		ctx := v8.NewContext(vm)
		ctx.RunScript(script, "main.js")
		str, _ := json.Marshal(makeObject())
		cmd := fmt.Sprintf("process(%s)", str)
		ctx.RunScript(cmd, "cmd.js")
		ctx.Close()
		vm.Close() // force disposal of the VM
	}
}

const script = `
	const process = (record) => {
		const res = [];
		for (let [k, v] of Object.entries(record)) {
			res.push({
				name: k,
				value: v,
			});
		}
		return JSON.stringify(res);
	};
`

func makeObject() interface{} {
	return map[string]interface{}{
		"a": rand.Intn(1000000),
		"b": "AAAABBBBAAAABBBBAAAABBBBAAAABBBBAAAABBBB",
	}
}

func TestIsolateHeapLimitReached(t *testing.T) {
	t.Parallel()

	iso := v8.NewIsolate(v8.WithResourceConstraints(8<<20, 16<<20))
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	limit := iso.GetHeapStatistics().HeapSizeLimit

	// Reaching the limit repeatedly must neither crash the process, nor
	// raise the limit permanently.
	for i := 0; i < 3; i++ {
		_, err := ctx.RunScript(`{ const data = []; for (;;) data.push("x".repeat(1000) + Math.random()); }`, "oom.js")
		if !errors.Is(err, v8.ErrHeapLimitReached) {
			t.Fatalf("RunScript error: got %v, want ErrHeapLimitReached", err)
		}
		if !strings.HasPrefix(err.Error(), "ExecutionTerminated") {
			t.Errorf("RunScript error: got %q, want ExecutionTerminated prefix", err)
		}

		if got := iso.GetHeapStatistics().HeapSizeLimit; got != limit {
			t.Errorf("HeapSizeLimit after %d terminations: got %d, want %d", i+1, got, limit)
		}

		val, err := ctx.RunScript("40 + 2", "after.js")
		if err != nil {
			t.Fatalf("RunScript after termination failed: %v", err)
		}
		if val.Integer() != 42 {
			t.Errorf("RunScript after termination: got %v, want 42", val)
		}
	}
}

func TestNewIsolateWithConstraints(t *testing.T) {
	t.Parallel()

	iso := v8.NewIsolate(v8.WithResourceConstraints(
		8*1024*1024,
		16*1024*1024,
	))
	defer iso.Dispose()

	ctx := v8.NewContext(iso)
	defer ctx.Close()

	// First test - should work fine
	val, err := ctx.RunScript("1 + 2", "test.js")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !val.IsNumber() || val.Number() != 3 {
		t.Errorf("expected 3, got %v", val)
	}

	// Second test - should run out of memory without crashing the process
	val, err = ctx.RunScript(`
			const data = [];
			for (let i = 0; i < 1000 * 1000; i++) {
					data.push("large data chunk ".repeat(1000));
			}
			data.length;
		`, "memory-test.js")
	if err != nil {
		t.Logf("Memory test correctly returned error: %v", err)
	} else {
		t.Fatalf("Memory test completed unexpectedly: %v", val)
	}
}

const mib = 1 << 20

// newBudgetContext returns a context in a new isolate with an 8 MiB
// ArrayBuffer budget, disposed when the test ends.
func newBudgetContext(t *testing.T, opts ...v8.IsolateOption) *v8.Context {
	t.Helper()
	iso := v8.NewIsolate(append(opts, v8.WithArrayBufferBudget(8*mib))...)
	ctx := v8.NewContext(iso)
	t.Cleanup(func() {
		ctx.Close()
		iso.Dispose()
	})
	return ctx
}

func runRangeError(t *testing.T, ctx *v8.Context, script string) {
	t.Helper()
	_, err := ctx.RunScript(script, "budget.js")
	if err == nil || !strings.Contains(err.Error(), "RangeError") {
		t.Errorf("RunScript(%q) error: got %v, want a RangeError", script, err)
	}
}

func runInteger(t *testing.T, ctx *v8.Context, script string, want int64) {
	t.Helper()
	val, err := ctx.RunScript(script, "budget.js")
	if err != nil {
		t.Fatalf("RunScript(%q) error: %v", script, err)
	}
	if val.Integer() != want {
		t.Errorf("RunScript(%q): got %v, want %d", script, val, want)
	}
}

func TestArrayBufferBudgetRejectsArrayBufferOverBudget(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t, v8.WithResourceConstraints(0, 64*mib))

	runRangeError(t, ctx, `new ArrayBuffer(16 * 1024 * 1024)`)
}

func TestArrayBufferBudgetRejectsTypedArrayOverBudget(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t, v8.WithResourceConstraints(0, 64*mib))

	runRangeError(t, ctx, `new Float64Array(2 * 1024 * 1024)`) // 16 MiB
}

func TestArrayBufferBudgetAllowsAllocationWithinBudget(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t, v8.WithResourceConstraints(0, 64*mib))

	runInteger(t, ctx, `new ArrayBuffer(4 * 1024 * 1024).byteLength`, 4*mib)
}

func TestArrayBufferBudgetCountsAllLiveBuffers(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t, v8.WithResourceConstraints(0, 64*mib))

	// Each buffer fits on its own, but the two together do not.
	runRangeError(t, ctx, `globalThis.a = new ArrayBuffer(6 * 1024 * 1024); new ArrayBuffer(6 * 1024 * 1024)`)
}

func TestArrayBufferBudgetDoesNotCountGarbageBuffers(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t, v8.WithResourceConstraints(0, 64*mib))

	// Each buffer is garbage once the next is created; together they are
	// well over the budget.
	runInteger(t, ctx, `for (let i = 0; i < 20; i++) new ArrayBuffer(6 * 1024 * 1024); 1`, 1)
}

func TestArrayBufferBudgetAllowsSmallTypedArrayBufferWhenFull(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t, v8.WithResourceConstraints(0, 64*mib))

	// V8 keeps a 16-byte TypedArray on its heap and allocates its buffer
	// only when asked for; failing that allocation would abort the process.
	runInteger(t, ctx, `globalThis.a = new ArrayBuffer(8 * 1024 * 1024); new Uint8Array(16).buffer.byteLength`, 16)
}

func TestArrayBufferBudgetLeavesIsolateUsableAfterRejection(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t, v8.WithResourceConstraints(0, 64*mib))
	runRangeError(t, ctx, `new ArrayBuffer(16 * 1024 * 1024)`)

	runInteger(t, ctx, `40 + 2`, 42)
}

func TestArrayBufferBudgetAppliesWithoutResourceConstraints(t *testing.T) {
	t.Parallel()
	ctx := newBudgetContext(t)

	runRangeError(t, ctx, `new ArrayBuffer(16 * 1024 * 1024)`)
}

func TestArrayBufferAllocationIsUnboundedWithoutBudget(t *testing.T) {
	t.Parallel()
	iso := v8.NewIsolate(v8.WithResourceConstraints(0, 64*mib))
	defer iso.Dispose()
	ctx := v8.NewContext(iso)
	defer ctx.Close()

	// The backing store is not on the V8 heap, so the 64 MiB heap limit
	// does not stop a 128 MiB buffer.
	runInteger(t, ctx, `new ArrayBuffer(128 * 1024 * 1024).byteLength`, 128*mib)
}
