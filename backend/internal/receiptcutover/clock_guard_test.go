package receiptcutover

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

type clockOwner struct{ file, function string }
type clockRules map[clockOwner]map[string]int

// Count paths to the host and substitutions exactly. For virtual readings
// review only the owning functions, independent of the number of fault rows.
const scripted = -1

func TestCutoverClockInventory(t *testing.T) {
	want := clockRules{
		// Direct host probe, synctest refusal, and virtual budget faults.
		{"budget_test.go", "TestCutoverBudget/host_clock"}:                {"startBudget": 1},
		{"budget_test.go", "TestCutoverBudget/missing_initial_monotonic"}: {"startBudget": 1},
		{"budget_test.go", "trialBudget"}:                                 {"startBudgetWithClock": 1, "clockSample": scripted},
		{"budget_test.go", "setReading"}:                                  {".read": 1},
		{"budget_test.go", "atElapsed"}:                                   {"setReading": scripted, "clockSample": scripted},
		{"budget_test.go", "TestCutoverBudget"}:                           {"trialBudget": scripted, "setReading": scripted, "atElapsed": scripted, "clockSample": scripted, ".wall": scripted, ".instant": scripted, ".certain": scripted},
		{"budget_test.go", "TestCutoverWatchdog"}:                         {"trialBudget": scripted, "setReading": scripted, "clockSample": scripted},

		// Recorded default, direct controls and the only repeatable probes.
		{"clock_test.go", "newTestReader"}:            {"readClock": 1, ".wall": scripted},
		{"clock_test.go", "TestCutoverDefaultClock"}:  {".underlying": 1, "startBudgetWithClock": 1, "clockSample": scripted, ".wall": scripted},
		{"clock_test.go", "TestObserverDefaultClock"}: {"receiptObsLiveClock": 3, "receiptObsInput": 2, "underlying:": 2, "first:": 1, ".read": 1, "clockSample": scripted},
		{"clock_test.go", "TestCutoverHostInstall"}:   {"readClock": 1, ".read": 1},
		{"clock_test.go", "TestCutoverHostExpiry"}:    {"readClock": 1, "read:": 1, "repeatHostExpiry": 1},
		{"clock_test.go", "TestCutoverClockRepeat"}:   {"repeatHostExpiry": 1},

		// Driver wiring, scripted COMMIT ordering and independent charge checks.
		{"driver_test.go", "trialClock.start"}:            {"startBudgetWithClock": 1, "newTestReader": 1},
		{"driver_test.go", "trialClock.atElapsed"}:        {".read": 1, "clockSample": scripted},
		{"driver_test.go", "virtualReading"}:              {"clockSample": scripted},
		{"driver_test.go", "newDriverTrial"}:              {"newDriver": 1, ".start": 1},
		{"driver_test.go", "driverTrial.run"}:             {".start": 1},
		{"driver_test.go", "outcomeTx.Exec"}:              {"atElapsed": scripted},
		{"driver_test.go", "TestCutoverOutcome"}:          {"virtualReading": scripted, ".read": 1, "atElapsed": scripted},
		{"driver_test.go", "TestCutoverTraceDiagnostics"}: {".read": 1, "clockSample": scripted},
		{"commit_test.go", "commitWire.TraceQueryEnd"}:    {"atElapsed": scripted},
		{"commit_test.go", "TestCutoverLostReply"}:        {"virtualReading": scripted, ".read": 1},
		{"timeouts_test.go", "chargeBudget"}:              {".start": 1, ".read": 1},
		{"timeouts_test.go", "TestCutoverBudgetCharge"}:   {".start": 1, "startBudgetWithClock": 1, "clockSample": scripted},

		// Only final-reply and upgrade tests pass a frozen lock reader.
		{"locks_test.go", "newLockTrial"}:               {"openLockTrial(read)": 1},
		{"locks_test.go", "openLockTrial"}:              {"read:": 1},
		{"locks_test.go", "TestCutoverLockOrder"}:       {"newLockTrial(nil)": 2},
		{"locks_test.go", "TestCutoverDrain"}:           {"newLockTrial(nil)": 1},
		{"locks_test.go", "checkLockFailures"}:          {"newLockTrial(nil)": 1},
		{"locks_test.go", "TestCutoverLastLock"}:        {"newLockTrial(frozenClock())": 2, "newTestReader": 1, "atElapsed": scripted},
		{"preflight_test.go", "preflightTrial"}:         {"openLockTrial(nil)": 1},
		{"preflight_test.go", "TestCutoverPreflight"}:   {"newLockTrial(nil)": 1},
		{"preflight_test.go", "checkPreflightFaults"}:   {"atElapsed": scripted},
		{"install_test.go", "TestCutoverInstallFaults"}: {"atElapsed": scripted},
		{"observer_locks_test.go", "TestObserverLocks"}: {"newLockTrial(nil)": 1},

		// Session budgets, explicit boundaries, virtual teardown and real stalls.
		{"session_test.go", "TestCutoverStartup"}:       {"startTestBudget": 4, "atElapsed": scripted},
		{"session_test.go", "TestCutoverIdentity"}:      {"startTestBudget": 2},
		{"session_test.go", "checkFallback"}:            {"startTestBudget": 1},
		{"session_test.go", "TestCutoverOneConnection"}: {"startTestBudget": 6},
		{"session_test.go", "checkSessionBudget"}:       {"startTestBudget": 3, "atElapsed": scripted},
		{"session_test.go", "checkBoundedClose"}:        {"trialBudget": scripted},
		{"stall_test.go", "stallTrial.connect"}:         {"startTestBudget": 1},

		// Independent observer source, saved first stamp and recording wrapper.
		{"observer_session_test.go", "receiptObsLiveClock"}:         {"newTestReader": 1, "receiptObsClock": 1, "read:": 1, "clockSample": scripted},
		{"observer_session_test.go", "receiptObsLiveTimeline"}:      {"receiptObsLiveClock": 1},
		{"observer_integration_test.go", "receiptObsFollow"}:        {"receiptObsHandoff": 1, "receiptObsLiveClock": 1},
		{"late_commit_test.go", "TestCutoverLateCommit"}:            {"receiptObsHandoff": 1, "receiptObsLiveClock": 1},
		{"observer_integration_test.go", "receiptObsTrial.connect"}: {"receiptObsLiveClock": 1, "receiptObsInput": 1, "first:": 1, ".read": 1},

		// Scripted observer evidence, teardown, refusal and real coverage loss.
		{"observer_session_test.go", "receiptObsVerifyFaults"}: {".read": 1},
		{"observer_session_test.go", "receiptObsClockTest"}:    {"receiptObsLiveClock": 1, ".read": 1, "clockSample": scripted},
		{"observer_session_test.go", "receiptObsInterrupted"}:  {"receiptObsLiveClock": 1, ".read": 1},
		{"observer_locks_test.go", "receiptObsReadOrder"}:      {"receiptObsLiveClock": 1, ".read": 1, "clockSample": scripted},
		{"observer_test.go", "receiptObsNewScript"}:            {"receiptObsLiveClock": 1, ".read": 1, "clockSample": scripted},
		{"observer_test.go", "receiptObsSetupTest"}:            {"receiptObsLiveClock": 1, ".read": 1},
		{"observer_readback_test.go", "receiptObsCommitted"}:   {"receiptObsLiveClock": 2, ".read": 1, ".wall": scripted, ".instant": scripted},
		{"observer_time_test.go", "TestObserverTime"}:          {"receiptObsClock": 3, ".read": 1, "clockSample": scripted, ".wall": scripted, ".instant": scripted, ".certain": scripted},
		{"observer_time_test.go", "TestObserverTime/real-gap"}: {"readClock": 3},
	}
	if err := checkClockInventory(os.DirFS(pkgSrcDir), want); err != nil {
		t.Fatal(err)
	}
}

type clockSite struct {
	clockOwner
	op string
}

func checkClockInventory(tree fs.FS, want clockRules) error {
	entries, err := fs.ReadDir(tree, ".")
	if err != nil {
		return fmt.Errorf("list receiptcutover tests: %w", err)
	}
	found := make(map[clockSite][]token.Position)
	for owner, ops := range want {
		for op := range ops {
			found[clockSite{owner, op}] = nil
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := fs.ReadFile(tree, name)
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, name, src, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", name, err)
		}
		ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
			emit := func(op string) {
				owner := clockOwner{name, clockFunction(stack, op)}
				key := clockSite{owner, op}
				found[key] = append(found[key], set.PositionFor(n.Pos(), false))
			}
			clockOperations(n, stack, emit)
			return true
		})
	}

	var problems []string
	for site, positions := range found {
		expected := want[site.clockOwner][site.op]
		if len(positions) == expected || (expected == scripted && len(positions) > 0) {
			continue
		}
		where := site.file
		if len(positions) > 0 {
			where = positions[len(positions)-1].String()
		}
		count := fmt.Sprint(expected)
		if expected == scripted {
			count = "one or more"
		}
		problems = append(problems, fmt.Sprintf("%s %s %s: expected %s, found %d", where, site.function, site.op, count, len(positions)))
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return fmt.Errorf("%s\nBefore editing the table, trace the reader, handoff and repeat scope against receiptcutover/README.md", strings.Join(problems, "\n"))
	}
	return nil
}

// Closures belong to their named parent. Pin the raw exceptions to the
// specific subtest body, so moving a reference within a test also fails.
func clockFunction(stack []ast.Node, op string) string {
	owner := "package"
	for i, n := range stack {
		switch v := n.(type) {
		case *ast.FuncDecl:
			owner = v.Name.Name
			if v.Recv != nil {
				owner = strings.TrimPrefix(types.ExprString(v.Recv.List[0].Type), "*") + "." + owner
			}
		case *ast.FuncLit:
			if (owner != "TestCutoverBudget" || op != "startBudget") && (owner != "TestObserverTime" || op != "readClock") {
				continue
			}
			call, ok := stack[i-1].(*ast.CallExpr)
			if !ok || len(call.Args) < 2 || call.Args[len(call.Args)-1] != v {
				continue
			}
			switch types.ExprString(call.Fun) {
			case "t.Run", "budgetTrial":
				owner += "/" + strings.Trim(types.ExprString(call.Args[len(call.Args)-2]), `"`)
			}
		}
	}
	return owner
}

func clockOperations(n ast.Node, stack []ast.Node, emit func(string)) {
	write := func(x ast.Expr) {
		s, ok := ast.Unparen(x).(*ast.SelectorExpr)
		if !ok {
			return
		}
		switch s.Sel.Name {
		case "start":
			// Observer backend identity is a PostgreSQL timestamp.
			base := types.ExprString(s.X)
			if base == "backend" || strings.HasSuffix(base, ".backend") {
				return
			}
		case "read", "underlying", "first", "instant", "wall", "certain":
		default:
			return
		}
		emit("." + s.Sel.Name)
	}
	switch v := n.(type) {
	case *ast.AssignStmt:
		for _, lhs := range v.Lhs {
			write(lhs)
		}
	case *ast.RangeStmt:
		write(v.Key)
		write(v.Value)
	case *ast.IncDecStmt:
		write(v.X)
	case *ast.CompositeLit:
		clockLiteral(v, stack, emit)
	case *ast.Ident:
		switch v.Name {
		case "readClock", "startBudget", "startBudgetWithClock", "startTestBudget", "newTestReader", "newDriver",
			"repeatHostExpiry", "trialBudget", "atElapsed", "setReading", "virtualReading", "receiptObsLiveClock",
			"newLockTrial", "openLockTrial":
		default:
			return
		}
		parent := stack[len(stack)-1]
		switch p := parent.(type) {
		case *ast.FuncDecl, *ast.Field, *ast.TypeSpec, *ast.ImportSpec:
			return
		case *ast.ValueSpec:
			if slices.Contains(p.Names, v) {
				return
			}
		case *ast.AssignStmt:
			if p.Tok == token.DEFINE && slices.Contains(p.Lhs, ast.Expr(v)) {
				return
			}
		case *ast.RangeStmt:
			if p.Tok == token.DEFINE && (p.Key == v || p.Value == v) {
				return
			}
		case *ast.CallExpr:
			if p.Fun == v && (v.Name == "newLockTrial" || v.Name == "openLockTrial") && len(p.Args) > 0 {
				emit(v.Name + "(" + types.ExprString(p.Args[len(p.Args)-1]) + ")")
				return
			}
		}
		emit(v.Name)
	}
}

// Count the element literal, never a container, signature or existing value.
func clockLiteral(lit *ast.CompositeLit, stack []ast.Node, emit func(string)) {
	typ := lit.Type
	if typ == nil {
		for i := len(stack) - 1; i >= 0; i-- {
			if container, ok := stack[i].(*ast.CompositeLit); ok {
				switch t := container.Type.(type) {
				case *ast.ArrayType:
					typ = t.Elt
				case *ast.MapType:
					typ = t.Value
				}
				break
			}
		}
	}
	if ptr, ok := typ.(*ast.StarExpr); ok {
		typ = ptr.X
	}
	id, ok := typ.(*ast.Ident)
	if !ok {
		return
	}
	switch id.Name {
	case "clockSample", "receiptObsClock", "receiptObsInput", "receiptObsHandoff":
		emit(id.Name)
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			// Positional observer inputs and clocks are already counted above.
			if id.Name == "trialClock" || id.Name == "driver" {
				emit(id.Name + " positional")
				return
			}
			continue
		}
		switch key := types.ExprString(kv.Key); key {
		case "read", "underlying":
			emit(key + ":")
		case "start":
			if id.Name == "driver" {
				emit("start:")
			}
		case "first":
			if id.Name == "receiptObsInput" {
				emit("first:")
			}
		}
	}
}

func TestCutoverClockGuard(t *testing.T) {
	const file = "probe_test.go"
	const base = `//go:build ignore

package receiptcutover
// readClock and newDriver in prose are not uses.
func readClock() clockSample { panic("startBudget") }
func startTestBudget() { var c trialClock; c.start(ctx, a) }
func (c *trialClock) start() { _ = startBudgetWithClock }
func TestCutoverBudget() {
	t.Run("host_clock", func() { startBudget() })
	budgetTrial(t, "missing_initial_monotonic", func() { startBudget() })
}
func TestObserverTime() { t.Run("real-gap", func(){ readClock() }) }
func receiptObsFollow() { _ = receiptObsHandoff{binding, first}; /*capture*/ }
func other() {
	_ = time.Now()
	_ = []clockSample{first, last}
	backend.start = time.Now()
	a.backend.start = time.Time{}
	_ = receiptObsBackend{start: now}
	newLockTrial(t, db, nil)
	/*extra*/
}
`
	want := clockRules{
		{file, "trialClock.start"}:                            {"startBudgetWithClock": 1},
		{file, "TestCutoverBudget/host_clock"}:                {"startBudget": 1},
		{file, "TestCutoverBudget/missing_initial_monotonic"}: {"startBudget": 1},
		{file, "TestObserverTime/real-gap"}:                   {"readClock": 1},
		{file, "receiptObsFollow"}:                            {"receiptObsHandoff": 1},
		{file, "other"}:                                       {"newLockTrial(nil)": 1},
	}
	check := func(src string, rules clockRules) error {
		return checkClockInventory(fstest.MapFS{file: {Data: []byte(src)}}, rules)
	}
	reject := func(t *testing.T, src, owner, op string, expected, found int) {
		t.Helper()
		err := check(src, want)
		detail := fmt.Sprintf(" %s %s: expected %d, found %d", owner, op, expected, found)
		if err == nil || !strings.Contains(err.Error(), file+":") || !strings.Contains(err.Error(), detail) ||
			!strings.Contains(err.Error(), "Before editing the table") {
			t.Fatalf("inventory error=%v, want %s%s", err, file, detail)
		}
	}
	t.Run("allowed", func(t *testing.T) {
		if err := check(base, want); err != nil {
			t.Fatal(err)
		}
		const samples = "package p; func script(){ _ = []clockSample{{}, existing, {}} }"
		if err := check(samples, clockRules{{file, "script"}: {"clockSample": scripted}}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unexpected", func(t *testing.T) {
		reject(t, strings.Replace(base, "/*capture*/", "raw := readClock", 1), "receiptObsFollow", "readClock", 0, 1)
	})
	t.Run("package", func(t *testing.T) {
		reject(t, base+"var raw = readClock", "package", "readClock", 0, 1)
	})
	t.Run("moved", func(t *testing.T) {
		src := strings.Replace(base, `"real-gap"`, `"other"`, 1)
		reject(t, src, "TestObserverTime/other", "readClock", 0, 1)
	})
	t.Run("extra", func(t *testing.T) {
		reject(t, strings.Replace(base, "{ readClock() }", "{ readClock(); readClock() }", 1), "TestObserverTime/real-gap", "readClock", 1, 2)
	})
	t.Run("missing", func(t *testing.T) {
		err := check(strings.Replace(base, "startBudget()", "", 1), want)
		if err == nil || !strings.Contains(err.Error(), file+" TestCutoverBudget/host_clock startBudget: expected 1, found 0") {
			t.Fatalf("missing site: %v", err)
		}
	})
	t.Run("malformed", func(t *testing.T) {
		if err := check(base+"func broken(", want); err == nil || !strings.Contains(err.Error(), "parse "+file+": "+file+":") {
			t.Fatalf("parse error: %v", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		tree, err := fs.Sub(fstest.MapFS{}, "missing")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkClockInventory(tree, nil); err == nil || !strings.Contains(err.Error(), "list receiptcutover tests:") {
			t.Fatalf("directory error: %v", err)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		tree := fstest.MapFS{file: {Mode: fs.ModeSymlink, Data: []byte("missing")}}
		if err := checkClockInventory(tree, nil); err == nil || !strings.Contains(err.Error(), "read "+file+":") {
			t.Fatalf("read error: %v", err)
		}
	})
	for _, tc := range []struct{ name, code, op string }{
		{"direct", "startBudget()", "startBudget"},
		{"nested", "go func(){ alias := readClock; alias() }()", "readClock"},
		{"with-clock", "startBudgetWithClock(ctx, a, f)", "startBudgetWithClock"},
		{"owner", "c.read = readClock", ".read"},
		{"timeline", "line.read = func(){readClock()}", "readClock"},
		{"lock", "newLockTrial(t, db, custom)", "newLockTrial(custom)"},
		{"open", "openLockTrial(t, db, c, read)", "openLockTrial(read)"},
		{"driver", "newDriver()", "newDriver"},
		{"start", "d.start = f", ".start"},
		{"driver-key", "_ = driver{start: f}", "start:"},
		{"driver-position", "_ = driver{src, sessions, f, tx}", "driver positional"},
		{"reader", "line.read = f", ".read"},
		{"reader-key", "_ = trialClock{read: f}", "read:"},
		{"reader-position", "_ = trialClock{f, nil, a, b}", "trialClock positional"},
		{"source", "c.underlying = f", ".underlying"},
		{"saved-source", "in.first = &s", ".first"},
		{"range", "for _, c.read = range readers {}", ".read"},
		{"source-key", "_ = trialClock{underlying: f}", "underlying:"},
		{"input", "_ = receiptObsInput{}", "receiptObsInput"},
		{"first", "_ = receiptObsInput{first: &s}", "first:"},
		{"handoff", "_ = receiptObsHandoff{}", "receiptObsHandoff"},
		{"observer", "_ = receiptObsClock{}", "receiptObsClock"},
		{"live", "_ = receiptObsLiveClock", "receiptObsLiveClock"},
		{"projection", "_ = newTestReader", "newTestReader"},
		{"ordinary", "startTestBudget()", "startTestBudget"},
		{"literal", "_ = clockSample{instant: time.Now()}", "clockSample"},
		{"elided", "_ = []clockSample{existing, {}}", "clockSample"},
		{"wall", "s.wall = time.Now()", ".wall"},
		{"instant", "_, s.instant = a, b", ".instant"},
		{"certain", "s.certain = true", ".certain"},
		{"virtual", "trialBudget()", "trialBudget"},
		{"replace", "setReading()", "setReading"},
		{"advance", "c.atElapsed()", "atElapsed"},
		{"virtual-read", "_ = virtualReading", "virtualReading"},
		{"repeat", "repeatHostExpiry(run, log)", "repeatHostExpiry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject(t, strings.Replace(base, "/*extra*/", tc.code, 1), "other", tc.op, 0, 1)
		})
	}
}
