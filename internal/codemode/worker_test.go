package codemode

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tusharbhardwaj/toolyard/internal/goroutines"
)

// The worker tests spawn this test binary as the worker: TestMain, seeing
// the marker variable in the bare environment the parent builds, runs
// WorkerMain instead of the tests.
const testWorkerEnv = "TOOLYARD_CODEMODE_TEST_WORKER"

// sandboxProbeMain, set on platforms with a worker sandbox, runs the
// sandbox tests' probe instead of the tests when its own marker variable
// is set (sandbox_linux_test.go).
var sandboxProbeMain func() (code int, ran bool)

func TestMain(m *testing.M) {
	if os.Getenv(testWorkerEnv) == "1" {
		os.Exit(WorkerMain(os.Stdin, os.Stdout, os.Stderr))
	}
	if sandboxProbeMain != nil {
		if code, ran := sandboxProbeMain(); ran {
			os.Exit(code)
		}
	}
	os.Exit(m.Run())
}

// testWorker runs scripts in a child that is this test binary.
func testWorker() Worker {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	// MemoryMiB is left at the production default on purpose: the tests
	// must run at the cap that ships.
	return Worker{Path: exe, Env: []string{testWorkerEnv + "=1"}, AcquireWait: 200 * time.Millisecond}
}

func workerRuntime(f Caller, l Limits, adjust func(*Worker)) *Runtime {
	rt := New(f, l)
	w := testWorker()
	if adjust != nil {
		adjust(&w)
	}
	rt.SetWorker(w)
	return rt
}

// processGone reports whether pid no longer exists.
func processGone(pid int) bool {
	err := syscall.Kill(pid, 0)
	return errors.Is(err, syscall.ESRCH)
}

func TestWorkerRunsPlainScript(t *testing.T) {
	rt := workerRuntime(newFake(), Limits{}, nil)
	text, failed := rt.ExecuteToolCode(context.Background(), "print(\"hi\")\nresult = {\"k\": [1, 2.5, \"s\", None, True]}", "")
	if failed || text != "Print output:\nhi\n\nExecution completed successfully.\nReturn value: {\"k\": [1, 2.5, \"s\", null, true]}\n\nEnvironment:\n  Tool calls: 0" {
		t.Fatalf("worker output (failed=%v):\n%s", failed, text)
	}
	if !processGone(int(rt.lastPID.Load())) {
		t.Fatalf("worker %d is still alive", rt.lastPID.Load())
	}
	// Errors travel with their kind.
	text, failed = rt.ExecuteToolCode(context.Background(), "def broken(:\n  pass", "")
	if !failed || !strings.HasPrefix(text, "Execution syntax error:\n\ncode.star:1:13: got ':', want ')'") {
		t.Fatalf("worker syntax error:\n%s", text)
	}
	text, failed = rt.ExecuteToolCode(context.Background(), "x = {}\nresult = x[\"nope\"]", "")
	if !failed || !strings.Contains(text, "Error: key \"nope\" not in dict") || !strings.Contains(text, "Dictionary key not found.") {
		t.Fatalf("worker runtime error:\n%s", text)
	}
}

func TestWorkerHugeAllocationIsCleanError(t *testing.T) {
	f := newFake()
	rt := workerRuntime(f, Limits{}, nil)
	code := "print(\"about to allocate\")\nbig = [0] * (1 << 28)\nresult = len(big)"
	text, failed := rt.ExecuteToolCode(context.Background(), code, "")
	if !failed || !strings.Contains(text, "Execution runtime error:\n\nscript exceeded the memory limit (256 MiB)") {
		t.Fatalf("huge allocation (failed=%v):\n%s", failed, text)
	}
	if !strings.Contains(text, "Print Output:\nabout to allocate") {
		t.Fatalf("prints before the death should survive:\n%s", text)
	}
	if !processGone(int(rt.lastPID.Load())) {
		t.Fatalf("worker %d is still alive", rt.lastPID.Load())
	}
	// The parent is fine: the next script runs, in a fresh worker.
	text, failed = rt.ExecuteToolCode(context.Background(), multiCallScript, "outer reason from the client, long enough")
	if failed || !strings.HasPrefix(text, multiCallWant+"\n\nEnvironment:\n  Tool calls: 3, all succeeded (") {
		t.Fatalf("after the crash (failed=%v):\n%s", failed, text)
	}
	// Growing in a loop dies the same way.
	text, failed = rt.ExecuteToolCode(context.Background(), "l = []\nfor i in range(1 << 30):\n  l.append(\"x\" * 1024)\nresult = len(l)", "")
	if !failed || !strings.Contains(text, "script exceeded the memory limit") {
		t.Fatalf("slow growth (failed=%v):\n%s", failed, text)
	}
}

func TestWorkerTimeoutKillsProcess(t *testing.T) {
	slow := newFake()
	release := make(chan struct{})
	slow.handlers["BkCoreServices.get-all-clients"] = func(map[string]any) (*mcp.CallToolResult, error) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		return jsonResult([]any{})
	}
	rt := workerRuntime(slow, Limits{ScriptTimeout: 300 * time.Millisecond}, nil)
	start := time.Now()
	text, failed := rt.ExecuteToolCode(context.Background(), "result = BkCoreServices.get_all_clients()", "")
	close(release)
	if !failed || !strings.Contains(text, "script stopped: context deadline exceeded (limit 300ms)") {
		t.Fatalf("timeout (failed=%v):\n%s", failed, text)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("timeout took %s", took)
	}
	if !processGone(int(rt.lastPID.Load())) {
		t.Fatalf("worker %d survived the timeout", rt.lastPID.Load())
	}

	// A spin with no calls is stopped inside the worker by its own clock.
	rt = workerRuntime(newFake(), Limits{ScriptTimeout: 300 * time.Millisecond, MaxSteps: 1 << 62}, nil)
	text, failed = rt.ExecuteToolCode(context.Background(), "i = 0\nwhile True:\n  i += 1\nresult = i", "")
	if !failed || !strings.Contains(text, "script stopped: context deadline exceeded (limit 300ms)") {
		t.Fatalf("spin (failed=%v):\n%s", failed, text)
	}
	if !processGone(int(rt.lastPID.Load())) {
		t.Fatalf("spinning worker %d survived", rt.lastPID.Load())
	}
}

// A service manager that signals every process of the unit (systemd's
// default KillMode) must not cut a running script: the gateway drains on
// SIGTERM and owns its workers' lifetime.
func TestWorkerIgnoresStopSignals(t *testing.T) {
	slow := newFake()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	slow.handlers["BkCoreServices.get-all-clients"] = func(map[string]any) (*mcp.CallToolResult, error) {
		entered <- struct{}{}
		<-release
		return jsonResult([]any{})
	}
	rt := workerRuntime(slow, Limits{}, nil)
	done := make(chan struct{})
	var text string
	var failed bool
	go func() {
		defer close(done)
		text, failed = rt.ExecuteToolCode(context.Background(), "result = BkCoreServices.get_all_clients()", "")
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the script never reached its nested call")
	}
	pid := int(rt.lastPID.Load())
	if pid <= 0 {
		t.Fatal("no worker pid recorded")
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		if err := syscall.Kill(pid, sig); err != nil {
			t.Fatalf("send %v: %v", sig, err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if processGone(pid) {
		t.Fatal("the worker died from a stop signal")
	}
	close(release)
	<-done
	if failed || !strings.Contains(text, "Execution completed successfully") {
		t.Fatalf("a stop signal cut the script (failed=%v):\n%s", failed, text)
	}
}

func TestNestedCallPanicFailsOnlyTheScript(t *testing.T) {
	f := newFake()
	f.handlers["BkCoreServices.get-all-clients"] = func(map[string]any) (*mcp.CallToolResult, error) {
		panic("tool exploded")
	}
	bothWays(t, f, Limits{}, func(t *testing.T, rt *Runtime) {
		before := goroutines.Panics()
		text, failed := rt.ExecuteToolCode(context.Background(), "result = BkCoreServices.get_all_clients()", "")
		if !failed || !strings.Contains(text, "internal error during the call") || !strings.Contains(text, "outcome is unknown") {
			t.Fatalf("a panicking tool did not fail the script cleanly (failed=%v):\n%s", failed, text)
		}
		if goroutines.Panics() <= before {
			t.Fatal("the panic was not reported")
		}
		text, failed = rt.ExecuteToolCode(context.Background(), `result = BkCoreServices.get_client(clientId="vai-us")`, "")
		if failed || !strings.Contains(text, "Execution completed successfully") {
			t.Fatalf("the runtime did not serve the next script (failed=%v):\n%s", failed, text)
		}
	})
}

func TestWorkerConcurrencyIsCapped(t *testing.T) {
	slow := newFake()
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	slow.handlers["BkCoreServices.get-all-clients"] = func(map[string]any) (*mcp.CallToolResult, error) {
		started <- struct{}{}
		<-release
		return jsonResult([]any{})
	}
	rt := workerRuntime(slow, Limits{}, func(w *Worker) { w.MaxConcurrent = 2; w.AcquireWait = 100 * time.Millisecond })

	var wg sync.WaitGroup
	var mu sync.Mutex
	var outputs []string
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			text, _ := rt.ExecuteToolCode(context.Background(), "result = BkCoreServices.get_all_clients()", "")
			mu.Lock()
			outputs = append(outputs, text)
			mu.Unlock()
		}()
	}
	<-started
	<-started
	// Both slots are taken and blocked in a nested call; a third run waits
	// briefly, then is refused without starting a worker.
	text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "code mode is busy: 2 scripts are already running; try again in a moment") {
		t.Fatalf("third run (failed=%v):\n%s", failed, text)
	}
	close(release)
	wg.Wait()
	for _, out := range outputs {
		if !strings.Contains(out, "Execution completed successfully") {
			t.Fatalf("a capped run failed:\n%s", out)
		}
	}
	// Slots are free again.
	if text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", ""); failed {
		t.Fatalf("after release:\n%s", text)
	}
}

func TestWorkerCrashIsCleanError(t *testing.T) {
	// A worker that exits without reporting.
	rt := workerRuntime(newFake(), Limits{}, shWorker("echo boom >&2; exit 3"))
	text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "Execution runtime error:\n\nscript worker crashed (exit status 3: boom)") {
		t.Fatalf("crash (failed=%v):\n%s", failed, text)
	}
	// A worker that cannot start.
	rt = workerRuntime(newFake(), Limits{}, func(w *Worker) { w.Path = "/nonexistent/toolyard" })
	text, failed = rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "could not start the script worker") {
		t.Fatalf("no binary (failed=%v):\n%s", failed, text)
	}
	// A worker that reports garbage and hangs is killed by the wall clock.
	rt = workerRuntime(newFake(), Limits{ScriptTimeout: 300 * time.Millisecond}, shWorker("echo not-json; sleep 30"))
	text, failed = rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "script stopped: context deadline exceeded (limit 300ms)") {
		t.Fatalf("hang (failed=%v):\n%s", failed, text)
	}
	if !processGone(int(rt.lastPID.Load())) {
		t.Fatalf("hung worker %d survived", rt.lastPID.Load())
	}
}

func TestWorkerEnvironmentIsBare(t *testing.T) {
	t.Setenv("TOOLYARD_SECRET_FOR_TEST", "must-not-leak")
	// Report the environment as a fake "done" message.
	rt := workerRuntime(newFake(), Limits{}, shWorker(`printf '{"type":"done","hasResult":true,"result":"%s"}\n' "$(env | tr '\n' ' ' | tr -d '"')"`))
	text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if failed {
		t.Fatalf("env probe:\n%s", text)
	}
	if strings.Contains(text, "must-not-leak") || strings.Contains(text, "PATH=") || strings.Contains(text, "HOME=") {
		t.Fatalf("worker environment leaks the parent's:\n%s", text)
	}
	for _, want := range []string{MemoryEnv + "=256", "GOMEMLIMIT=192MiB", "GOMAXPROCS=2", "GOTRACEBACK=none"} {
		if !strings.Contains(text, want) {
			t.Fatalf("worker environment missing %s:\n%s", want, text)
		}
	}
}

func TestLimitsText(t *testing.T) {
	rt := New(newFake(), Limits{})
	if got := rt.LimitsText(); got != "Limits per run: 5 minutes wall clock, 100 tool calls, 1 MiB of output, 256 MiB of memory." {
		t.Fatalf("LimitsText = %q", got)
	}
	// MaxOutputBytes is clamped to the 2 MiB cap and the text says so.
	rt = New(newFake(), Limits{ScriptTimeout: 90 * time.Second, MaxCalls: 7, MaxOutputBytes: 3 << 20})
	rt.SetWorker(Worker{MemoryMiB: 128})
	if got := rt.LimitsText(); got != "Limits per run: 1m30s wall clock, 7 tool calls, 2 MiB of output, 128 MiB of memory." {
		t.Fatalf("LimitsText = %q", got)
	}
}

// shWorker is a fake worker: a shell script standing in for the child. It
// runs unsandboxed: the sandbox lets a worker run its own binary and
// nothing else, so a shell and the tools it starts would be refused.
func shWorker(script string) func(*Worker) {
	return func(w *Worker) {
		w.Path = "/bin/sh"
		w.Args = []string{"-c", script}
		w.Env = nil
		w.Sandbox = SandboxOff
	}
}

// expectClean checks that a run that went wrong left nothing behind: the
// worker is gone and its concurrency slot is free.
func expectClean(t *testing.T, rt *Runtime, took time.Duration) {
	t.Helper()
	if took > 5*time.Second {
		t.Fatalf("run took %s", took)
	}
	if pid := int(rt.lastPID.Load()); pid != 0 && !processGone(pid) {
		t.Fatalf("worker %d is still alive", pid)
	}
	if n := rt.slotsInUse(); n != 0 {
		t.Fatalf("%d concurrency slots still held", n)
	}
}

// TestWorkerOversizedResultIsError: the review's repro. A huge returned
// value is refused in the worker before it is written, so neither side
// ever blocks on the pipe, and the run ends at once with the slot free.
func TestWorkerOversizedResultIsError(t *testing.T) {
	f := newFake()
	bothWays(t, f, Limits{}, func(t *testing.T, rt *Runtime) {
		if !rt.inProcess {
			rt.SetWorker(testWorker())
		}
		start := time.Now()
		text, failed := rt.ExecuteToolCode(context.Background(), `result = "x" * (66 << 20)`, "")
		if !failed || !strings.Contains(text, "result is 69206016 bytes; a returned value may be at most 1 MiB") {
			t.Fatalf("oversized result (failed=%v):\n%s", failed, text)
		}
		expectClean(t, rt, time.Since(start))
		// The structured form is measured after encoding.
		text, failed = rt.ExecuteToolCode(context.Background(), `result = {"k": ["y" * 1000] * 2000}`, "")
		if !failed || !strings.Contains(text, "a returned value may be at most 1 MiB") {
			t.Fatalf("oversized structured result (failed=%v):\n%s", failed, text)
		}
		// Just under the cap is fine.
		text, failed = rt.ExecuteToolCode(context.Background(), `result = "z" * 1000000`, "")
		if failed || !strings.Contains(text, "Return value: \"zzz") {
			t.Fatalf("result under the cap (failed=%v):\n%.200s", failed, text)
		}
	})
}

func TestOversizedCallArgumentsAndResultsAreErrors(t *testing.T) {
	f := newFake()
	f.handlers["BkCoreServices.get-all-clients"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(strings.Repeat("r", 7<<20)), nil
	}
	bothWays(t, f, Limits{}, func(t *testing.T, rt *Runtime) {
		f.reset()
		text, failed := rt.ExecuteToolCode(context.Background(), `result = BkCoreServices.get_client(clientId="a" * (5 << 20))`, "")
		if !failed || !strings.Contains(text, "arguments to BkCoreServices.get_client are 5242895 bytes; one call may pass at most 4 MiB") {
			t.Fatalf("oversized arguments (failed=%v):\n%.400s", failed, text)
		}
		if len(f.seen()) != 0 {
			t.Fatalf("an oversized call reached RouteCall: %d calls", len(f.seen()))
		}
		text, failed = rt.ExecuteToolCode(context.Background(), `result = BkCoreServices.get_all_clients()`, "")
		if !failed || !strings.Contains(text, "tool call failed for BkCoreServices.get_all_clients: the result is 7340032 bytes (7340034 as JSON text), more than code mode passes to a script (limit 6 MiB)") {
			t.Fatalf("oversized tool result (failed=%v):\n%.400s", failed, text)
		}
		expectClean(t, rt, 0)
	})
}

// TestWorkerOverlongLineIsKilled: a child that writes past the line limit
// is blocked on a pipe the parent stopped reading. The parent kills it and
// reports, instead of waiting for it.
func TestWorkerOverlongLineIsKilled(t *testing.T) {
	rt := workerRuntime(newFake(), Limits{}, shWorker(`head -c 20000000 /dev/zero | tr "\0" x; echo; sleep 30`))
	start := time.Now()
	text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "script worker crashed (it sent a message over the 8 MiB line limit)") {
		t.Fatalf("overlong line (failed=%v):\n%s", failed, text)
	}
	expectClean(t, rt, time.Since(start))
}

// TestWorkerNotReadingStdinDoesNotHang: a child that asks for a call and
// never reads the answer cannot hold the parent on the pipe; the deadline
// ends the run and the child.
func TestWorkerNotReadingStdinDoesNotHang(t *testing.T) {
	f := newFake()
	f.handlers["BkCoreServices.get_client"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(strings.Repeat("big", 100000)), nil
	}
	call := `{"type":"call","id":1,"server":"BkCoreServices","member":"get_client","args":{"clientId":"x"}}`
	rt := workerRuntime(f, Limits{ScriptTimeout: 400 * time.Millisecond}, shWorker(`echo '`+call+`'; sleep 30`))
	start := time.Now()
	text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "script stopped: context deadline exceeded (limit 400ms)") {
		t.Fatalf("stuck stdin (failed=%v):\n%s", failed, text)
	}
	expectClean(t, rt, time.Since(start))
	// Same for a child that never reads the start message.
	rt = workerRuntime(f, Limits{ScriptTimeout: 400 * time.Millisecond}, shWorker(`sleep 30`))
	start = time.Now()
	text, failed = rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "script stopped: context deadline exceeded (limit 400ms)") {
		t.Fatalf("silent child (failed=%v):\n%s", failed, text)
	}
	expectClean(t, rt, time.Since(start))
}

// TestWorkerSlotsSurviveFailures: four bad runs in a row leave code mode
// as available as before.
func TestWorkerSlotsSurviveFailures(t *testing.T) {
	rt := workerRuntime(newFake(), Limits{ScriptTimeout: 300 * time.Millisecond}, func(w *Worker) { w.MaxConcurrent = 2; w.AcquireWait = 100 * time.Millisecond })
	for i := 0; i < 4; i++ {
		rt.SetWorker(func() Worker {
			w := testWorker()
			w.MaxConcurrent, w.AcquireWait = 2, 100*time.Millisecond
			if i%2 == 1 {
				shWorker(`head -c 20000000 /dev/zero | tr "\0" x; echo; sleep 30`)(&w)
			}
			return w
		}())
		code := `result = "x" * (66 << 20)`
		text, failed := rt.ExecuteToolCode(context.Background(), code, "")
		if !failed {
			t.Fatalf("run %d should fail:\n%s", i, text)
		}
		expectClean(t, rt, 0)
	}
	rt.SetWorker(testWorker())
	if text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", ""); failed {
		t.Fatalf("after four failures:\n%s", text)
	}
}

// TestWorkerCapSetupFailureIsClear: a worker that cannot apply its memory
// cap, or is killed by a syscall filter trying, is reported as exactly that.
func TestWorkerCapSetupFailureIsClear(t *testing.T) {
	rt := workerRuntime(newFake(), Limits{}, shWorker(`echo "codemode-worker: memory cap: operation not permitted" >&2; exit 1`))
	text, failed := rt.ExecuteToolCode(context.Background(), "result = 1", "")
	want := "code mode worker could not apply its memory cap (codemode-worker: memory cap: operation not permitted); if toolyard runs under systemd with SystemCallFilter, allow setrlimit and prlimit64"
	if !failed || !strings.Contains(text, want) {
		t.Fatalf("cap failure (failed=%v):\n%s", failed, text)
	}
	rt = workerRuntime(newFake(), Limits{}, shWorker(`kill -SYS $$`))
	text, failed = rt.ExecuteToolCode(context.Background(), "result = 1", "")
	if !failed || !strings.Contains(text, "code mode worker could not apply its memory cap (signal: bad system call") {
		t.Fatalf("SIGSYS (failed=%v):\n%s", failed, text)
	}
	expectClean(t, rt, 0)
}

func TestOutputLimitIsClamped(t *testing.T) {
	rt := New(newFake(), Limits{MaxOutputBytes: 100 << 20})
	if rt.Limits().MaxOutputBytes != maxOutputCap {
		t.Fatalf("MaxOutputBytes = %d, want the %d cap", rt.Limits().MaxOutputBytes, maxOutputCap)
	}
	// A single print past a megabyte is cut, never a protocol failure.
	rt = workerRuntime(newFake(), Limits{MaxOutputBytes: maxOutputCap}, nil)
	text, failed := rt.ExecuteToolCode(context.Background(), `print("p" * (3 << 20))`+"\nresult = 1", "")
	if failed || !strings.Contains(text, "… [print truncated]") {
		t.Fatalf("huge print (failed=%v):\n%.300s", failed, text)
	}
}

// TestWorkerDecodesLargeResultsAtDefaultCap runs at the memory cap that
// ships: a structured tool result near the 6 MiB cap decodes into script
// values and can be worked on, and tens of thousands of small dicts fit.
func TestWorkerDecodesLargeResultsAtDefaultCap(t *testing.T) {
	f := newFake()
	var rows []any
	for i := 0; i < 128000; i++ {
		rows = append(rows, map[string]any{"id": 1234567 + i, "name": "abcdefghijklmnop"})
	}
	f.handlers["BkCoreServices.get-all-clients"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return jsonResult(rows)
	}
	rt := workerRuntime(f, Limits{}, nil)
	if got, want := rt.Worker().MemoryMiB, DefaultWorker().withDefaults().MemoryMiB; got != want || got != 256 {
		t.Fatalf("test worker cap %d, production default %d", got, want)
	}
	body, _ := jsonResult(rows)
	if n := len(resultText(body, "x")); n < 5<<20 || n > maxCallResultBytes {
		t.Fatalf("fixture result is %d bytes; want between 5 MiB and the %d cap", n, maxCallResultBytes)
	}
	text, failed := rt.ExecuteToolCode(context.Background(), `
rows = BkCoreServices.get_all_clients()
result = {"rows": len(rows), "first": rows[0]["name"], "last_id": rows[-1]["id"], "sum_tail": rows[-1]["id"] + rows[-2]["id"]}
`, "")
	if failed {
		t.Fatalf("5 MiB result at the default cap:\n%.600s", text)
	}
	for _, want := range []string{`"rows": 128000`, `"first": "abcdefghijklmnop"`, `"last_id": 1362566`, `"sum_tail": 2725131`, "[TOOL] echo stopped: tool answers used their 768 KiB share of the output"} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q:\n%.600s", want, text)
		}
	}
	text, failed = rt.ExecuteToolCode(context.Background(), `result = len([{"i": i, "n": "x" * 8} for i in range(50000)])`, "")
	if failed || !strings.Contains(text, "Return value: 50000") {
		t.Fatalf("50k dicts at the default cap (failed=%v):\n%.400s", failed, text)
	}
	expectClean(t, rt, 0)
}

// TestOversizedErrorTextsAreBounded: an error message the script raises,
// and a failed or held tool result the parent relays, are cut to 64 KiB
// before they cross the pipe, so they abort the script instead of
// breaking the protocol.
func TestOversizedErrorTextsAreBounded(t *testing.T) {
	f := newFake()
	f.handlers["BkCoreServices.get_client"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError(strings.Repeat("e", 9<<20)), nil
	}
	f.handlers["BkCoreServices.upsert_bifrost_virtual_key_actor"] = func(map[string]any) (*mcp.CallToolResult, error) {
		res := mcp.NewToolResultText("held: " + strings.Repeat("h", 9<<20))
		res.Meta = &mcp.Meta{AdditionalFields: map[string]any{"toolyard.deferred": true}}
		return res, nil
	}
	bothWays(t, f, Limits{}, func(t *testing.T, rt *Runtime) {
		text, failed := rt.ExecuteToolCode(context.Background(), `fail("m" * (9 << 20))`, "")
		if !failed || strings.Contains(text, "worker crashed") || !strings.Contains(text, "… [error message truncated at 64 KiB]") ||
			!strings.HasPrefix(text, "Execution runtime error:\n\nTraceback") {
			t.Fatalf("huge fail() (failed=%v):\n%.300s …\n%s", failed, text, text[len(text)-400:])
		}
		text, failed = rt.ExecuteToolCode(context.Background(), `result = BkCoreServices.get_client(clientId="x")`, "")
		if !failed || strings.Contains(text, "worker crashed") ||
			!strings.Contains(text, "tool call failed for BkCoreServices.get_client: eeee") || !strings.Contains(text, "… [error text truncated at 64 KiB]") {
			t.Fatalf("huge error result (failed=%v):\n%.300s", failed, text)
		}
		text, failed = rt.ExecuteToolCode(context.Background(), `result = BkCoreServices.upsert_bifrost_virtual_key_actor(email="a", userId="b", virtualKeyHash="c")`, "")
		if !failed || strings.Contains(text, "worker crashed") ||
			!strings.Contains(text, "tool call failed for BkCoreServices.upsert_bifrost_virtual_key_actor: held: hhh") || !strings.Contains(text, "… [error text truncated at 64 KiB]") {
			t.Fatalf("huge held result (failed=%v):\n%.300s", failed, text)
		}
		if len(text) > 2*maxOutputCap {
			t.Fatalf("response is %d bytes", len(text))
		}
		expectClean(t, rt, 0)
	})
}
