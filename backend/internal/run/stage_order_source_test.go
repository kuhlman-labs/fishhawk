package run

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// orderSource is the production code of the backend, read for the places that lock
// or write a stage or a run row and for the callers that move a stage. Both start
// from the SQL text, so a new query, a new helper or a new caller is found by itself.
type orderSource struct {
	funcs map[string]*orderFunc // "package.Func" or "package.Type.Method"
	named map[string]string     // "package.name" of an SQL constant, "query.Name" of a generated query → its steps
}

type orderFunc struct {
	pkg, name string
	hasTx     bool
	queries   bool     // its file imports generated queries
	refs      []string // in the order of the source
}

var (
	orderLockSQL  = regexp.MustCompile(`fishhawk:stage-order:`)
	orderTable    = `(?:ONLY\s+)?"?(?:public"?\."?)?(stages|runs|` + orderAnyTable + `)"?(?:[^\w]|$)`
	orderRead     = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+` + orderTable)
	orderRowLock  = regexp.MustCompile(`(?i)\bFOR\s+(?:NO\s+KEY\s+)?UPDATE\b|\bFOR\s+(?:KEY\s+)?SHARE\b`)
	orderRowWrite = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|MERGE\s+INTO|UPDATE|DELETE\s+FROM|LOCK\s+(?:TABLE\s+)?)\s*` + orderTable)
	orderComment  = regexp.MustCompile(`(?m)^\s*--.*$`)
	orderWhere    = regexp.MustCompile(`(?i)\bWHERE\b`)
	orderState    = regexp.MustCompile(`(?is)\bSET\b.*\bstate"?\s*=`)
)

// orderAnyTable stands for a table name that the SQL text gets when it runs.
const orderAnyTable = "\x00"

// orderSteps names what one SQL text does, one step per table: "order", "stage" and
// "run" for a lock, "stage!" for a write of a stage's state, "stage+" and "run+"
// for a new row, "stage~" and "run~" for another write. A table known only when
// the SQL runs is "any".
func orderSteps(sql string) string {
	sql = orderComment.ReplaceAllString(sql, "")
	if orderLockSQL.MatchString(sql) {
		return "order"
	}
	var steps []string
	add := func(table, suffix string) {
		step := map[string]string{"stages": "stage", "runs": "run", orderAnyTable: "any"}[strings.ToLower(table)] + suffix
		if !slices.Contains(steps, step) {
			steps = append(steps, step)
		}
	}
	if orderRowLock.MatchString(sql) {
		for _, m := range orderRead.FindAllStringSubmatch(sql, -1) {
			add(m[1], "")
		}
	}
	for _, m := range orderRowWrite.FindAllStringSubmatchIndex(sql, -1) {
		verb, table := strings.ToUpper(sql[m[2]:m[3]]), sql[m[4]:m[5]]
		switch {
		case strings.HasPrefix(verb, "LOCK"):
			add(table, "")
		case strings.HasPrefix(verb, "INSERT"):
			add(table, "+")
		case strings.EqualFold(table, "stages") && orderState.MatchString(orderWhere.Split(sql[m[0]:], 2)[0]):
			add(table, "!")
		default:
			add(table, "~")
		}
	}
	return strings.Join(steps, " ")
}

func readOrderSource(t *testing.T) *orderSource {
	t.Helper()
	src := &orderSource{funcs: map[string]*orderFunc{}, named: map[string]string{}}
	fset := token.NewFileSet()
	err := filepath.WalkDir("../..", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("../..", p)
		if err != nil {
			return err
		}
		rel = strings.TrimPrefix(filepath.ToSlash(rel), "internal/")
		src.addFile(rel, file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return src
}

func (s *orderSource) addFile(rel string, file *ast.File) {
	pkg, generated := path.Base(path.Dir(rel)), path.Base(path.Dir(rel)) == "db"
	imports, queries := map[string]string{}, false
	for _, i := range file.Imports {
		p, _ := strconv.Unquote(i.Path.Value)
		name := path.Base(p)
		if i.Name != nil {
			name = i.Name.Name
		}
		imports[name] = path.Base(p)
		queries = queries || path.Base(p) == "db"
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				v, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, value := range v.Values {
					if steps := orderSteps(literals(value)); steps != "" && i < len(v.Names) {
						name := v.Names[i].Name
						if generated { // const lockRunForUpdate is behind the method LockRunForUpdate
							s.named["query."+strings.ToUpper(name[:1])+name[1:]] = steps
							continue
						}
						s.named[pkg+"."+name] = steps
					}
				}
			}
		case *ast.FuncDecl:
			if generated || d.Body == nil {
				continue
			}
			f := &orderFunc{pkg: pkg, name: d.Name.Name, queries: queries}
			// A transaction handed over, or a function that gets one: both work inside it.
			ast.Inspect(d.Type.Params, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Tx" || sel.Sel.Name == "Queries") {
					f.hasTx = true
				}
				return true
			})
			var visit func(n ast.Node) bool
			visit = func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BinaryExpr: // SQL put together from parts is one text
					if n.Op != token.ADD {
						return true
					}
					text, parts := joined(n)
					if text == "" {
						return true
					}
					if steps := orderSteps(text); steps != "" {
						f.refs = append(f.refs, "sql:"+steps)
					}
					for _, part := range parts {
						ast.Inspect(part, visit)
					}
					return false
				case *ast.BasicLit:
					if v, err := strconv.Unquote(n.Value); err == nil && n.Kind == token.STRING && orderSteps(v) != "" {
						steps := orderSteps(v)
						f.refs = append(f.refs, "sql:"+steps)
					}
				case *ast.SelectorExpr:
					if x, ok := n.X.(*ast.Ident); ok && imports[x.Name] != "" {
						f.refs = append(f.refs, imports[x.Name]+"."+n.Sel.Name)
						return false
					}
					f.refs = append(f.refs, "method:"+n.Sel.Name)
				case *ast.Ident:
					f.refs = append(f.refs, pkg+"."+n.Name)
				}
				return true
			}
			ast.Inspect(d.Body, visit)
			at := path.Dir(rel) + "." + receiver(d) + d.Name.Name
			s.funcs[at] = f
		}
	}
}

// receiver returns "Type." for a method. A list names no file and no line, so that
// moving code does not change it.
func receiver(d *ast.FuncDecl) string {
	if d.Recv == nil {
		return ""
	}
	name := ""
	ast.Inspect(d.Recv.List[0].Type, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && name == "" {
			name = id.Name + "."
		}
		return true
	})
	return name
}

// joined returns a sum of strings as one text, with orderAnyTable for every part
// that is no literal, and those parts. A sum without a literal is no text.
func joined(e ast.Expr) (text string, parts []ast.Expr) {
	switch e := e.(type) {
	case *ast.BinaryExpr:
		left, a := joined(e.X)
		right, b := joined(e.Y)
		if left+right == orderAnyTable+orderAnyTable {
			return orderAnyTable, append(a, b...)
		}
		return left + right, append(a, b...)
	case *ast.BasicLit:
		if v, err := strconv.Unquote(e.Value); err == nil && e.Kind == token.STRING {
			return v, nil
		}
	}
	return orderAnyTable, []ast.Expr{e}
}

func literals(e ast.Expr) string {
	var b strings.Builder
	ast.Inspect(e, func(n ast.Node) bool {
		if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING {
			v, _ := strconv.Unquote(l.Value)
			b.WriteString(v)
		}
		return true
	})
	return b.String()
}

// rowOrder gives every function that locks or writes a stage or a run row its
// steps in the order of the source, with those of the helpers it hands its
// transaction to. A repeated step counts once. onlyAudit names the functions
// outside package audit whose steps all come from an audit append.
func (s *orderSource) rowOrder() (out map[string]string, onlyAudit map[string]bool) {
	steps, fromAudit := maps.Clone(s.named), map[string]bool{}
	out, onlyAudit = map[string]string{}, map[string]bool{}
	for changed := true; changed; {
		changed = false
		for at, f := range s.funcs {
			var seq []string
			audits := f.pkg != "audit"
			for _, ref := range f.refs {
				name, found := ref, ""
				if lit, ok := strings.CutPrefix(ref, "sql:"); ok {
					found = lit
				} else if m, ok := strings.CutPrefix(ref, "method:"); ok {
					if name = "query." + m; !f.queries || steps[name] == "" {
						name = f.pkg + "." + m
					}
				}
				if found == "" {
					found = steps[name]
				}
				if found != "" && !strings.HasPrefix(name, "audit.") && !fromAudit[name] {
					audits = false
				}
				for _, step := range strings.Fields(found) {
					if !slices.Contains(seq, step) {
						seq = append(seq, step)
					}
				}
			}
			got := strings.Join(seq, " ")
			if got == "" || got == out[at] && audits == onlyAudit[at] {
				continue
			}
			out[at], onlyAudit[at], changed = got, audits, true
			if f.hasTx {
				steps[f.pkg+"."+f.name], fromAudit[f.pkg+"."+f.name] = got, audits
			}
		}
	}
	return out, onlyAudit
}

// movers returns the functions that move a stage and are called from outside a
// transaction: the repository's methods and, in this package, their callers.
func (s *orderSource) movers() map[string]bool {
	moves := map[string]bool{}
	rows, _ := s.rowOrder()
	for at, steps := range rows {
		if f := s.funcs[at]; f.pkg == "run" && strings.Contains(steps, "stage!") {
			moves[f.name] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, f := range s.funcs {
			if f.pkg == "run" && !moves[f.name] && s.callsMover(f, moves) {
				moves[f.name], changed = true, true
			}
		}
	}
	return moves
}

// callsMover also counts a method of the same name on something else, such as the
// HTTP client of the MCP server; the list says so.
func (s *orderSource) callsMover(f *orderFunc, moves map[string]bool) bool {
	return slices.ContainsFunc(f.refs, func(ref string) bool {
		if m, ok := strings.CutPrefix(ref, "method:"); ok {
			return moves[m]
		}
		m, ok := strings.CutPrefix(ref, "run.")
		return ok && moves[m]
	})
}

// callers returns every function outside this package that moves a stage. The ones
// in here pass the refusal on.
func (s *orderSource) callers() []string {
	moves := s.movers()
	var out []string
	for at, f := range s.funcs {
		if f.pkg != "run" && s.callsMover(f, moves) {
			out = append(out, at)
		}
	}
	slices.Sort(out)
	return out
}

// readOrderList reads a list of testdata: a place and its columns.
func readOrderList(t *testing.T, name string) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	out, last := map[string][]string{}, ""
	for line := range strings.Lines(string(raw)) {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		cols := strings.Split(line, " | ")
		if out[cols[0]] != nil {
			t.Errorf("%s names %s twice", name, cols[0])
		}
		if cols[0] < last {
			t.Errorf("%s: %s belongs before %s; keep the lines sorted", name, cols[0], last)
		}
		last = cols[0]
		out[cols[0]] = cols[1:]
	}
	return out
}

// before reports whether both steps occur and a comes first.
func before(steps []string, a, b string) bool {
	i, j := slices.Index(steps, a), slices.Index(steps, b)
	return i >= 0 && j >= 0 && i < j
}

// Every place that locks or moves a stage is on one of the two lists, with its lock
// order or with what it does when the order of the stages refuses it. A new place
// fails here until somebody has thought about both.
func TestStageOrder_Lists(t *testing.T) {
	src := readOrderSource(t)
	listed := readOrderList(t, "stage_order_rows.txt")
	rows, onlyAudit := src.rowOrder()
	for _, at := range slices.Sorted(maps.Keys(rows)) {
		steps := strings.Fields(rows[at])
		for _, row := range []string{"stage", "stage!", "stage~", "run", "run~", "any", "any~"} {
			if before(steps, row, "order") {
				t.Errorf("%s takes the stage order lock after %q: a deadlock with every other move of the stage", at, row)
			}
		}
		if onlyAudit[at] && !slices.Contains(steps, "order") {
			continue
		}
		cols := listed[at]
		delete(listed, at)
		if len(cols) == 0 || cols[0] != rows[at] {
			t.Errorf(`%s locks or writes a stage or a run row in the order %q; listed is %q.
Before you change backend/internal/run/testdata/stage_order_rows.txt, check:
  - the order is order, stage, run. Taking a row first can deadlock with every other move of the stage;
  - it writes the state of a stage ("stage!") only under the stage order lock, or the write can neither start nor reopen a stage.
Then write this line, sorted by name:
  %s | %s
and add " | <why this is safe>" if one of the two does not hold.`, at, rows[at], cols, at, rows[at])
			continue
		}
		unordered := slices.Contains(steps, "stage!") && !slices.Contains(steps, "order")
		if (unordered || before(steps, "run", "stage")) && len(cols) < 2 {
			t.Errorf("testdata/stage_order_rows.txt: %s needs the reason for its order %q", at, rows[at])
		}
	}
	for at := range listed {
		t.Errorf("testdata/stage_order_rows.txt: %s locks no row any more; remove the line", at)
	}

	kinds := []string{"start", "reopen", "resume", "restore", "settle", "other"}
	listed = readOrderList(t, "stage_order_callers.txt")
	callers := src.callers()
	for _, at := range callers {
		if cols := listed[at]; len(cols) != 2 || !slices.Contains(kinds, cols[0]) || cols[1] == "" {
			t.Errorf(`%s moves a stage; listed is %q.
Before you add it to backend/internal/run/testdata/stage_order_callers.txt, check what happens when the move is refused
because of the order of the stages (ImplementNotFinishedError, LaterStageAtWorkError):
  - it waits and tries again, or tells a person which stage it waits for and what to do. It never fails the stage or the run;
  - no pass, retry, slot, vote or budget entry is used up, also when the refusal comes after a trigger was written.
Then write one line, sorted by name:
  %s | <one of %s> | <what it does when refused, and what it has spent by then>`, at, cols, at, strings.Join(kinds, ", "))
		}
		delete(listed, at)
	}
	for at := range listed {
		t.Errorf("testdata/stage_order_callers.txt: %s moves no stage any more; remove the line", at)
	}
	if len(rows) < 100 || len(callers) < 80 {
		t.Errorf("found %d places and %d callers; the search itself is broken", len(rows), len(callers))
	}
}

// The search finds what it is there for, also through a helper and a callback.
func TestStageOrder_ListsFindNewPlaces(t *testing.T) {
	src := readOrderSource(t)
	file, err := parser.ParseFile(token.NewFileSet(), "new.go", `package server
import "github.com/kuhlman-labs/fishhawk/backend/internal/run"
func wrong(ctx context.Context, tx pgx.Tx) {
	tx.Exec(ctx, `+"`SELECT 1 FROM stages\nWHERE id = $1 FOR UPDATE`"+`)
	run.TransitionStageFromTx(ctx, tx, id, from, to)
}
func outer() { pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return wrong(ctx, tx) }) }
func (s *Server) starts() { s.cfg.RunRepo.TransitionStage(ctx, id, to, nil) }
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	src.addFile("server/new.go", file)
	rows, _ := src.rowOrder()
	for _, at := range []string{"server.wrong", "server.outer"} {
		if rows[at] != "stage order stage!" {
			t.Errorf("%s: %q", at, rows[at])
		}
	}
	for _, at := range []string{"server.wrong", "server.Server.starts"} {
		if !slices.Contains(src.callers(), at) {
			t.Errorf("%s is not among the callers", at)
		}
	}
}

func TestOrderSteps(t *testing.T) {
	for sql, want := range map[string]string{
		"SELECT 1 FROM stages WHERE id = $1 FOR UPDATE":                     "stage",
		"select 1 from only public.runs where id = $1 for no key update":    "run",
		`SELECT 1 FROM "stages" s JOIN runs r ON r.id = s.run_id FOR SHARE`: "stage run",
		"SELECT 1 FROM stages":                                                       "",
		"SELECT 1 FROM stages_old FOR UPDATE":                                        "",
		"UPDATE stages SET ended_at = now(), state = 'failed' WHERE id = $1":         "stage!",
		"UPDATE stages SET progress = $2 WHERE id = $1 AND state = 'running'":        "stage~",
		"UPDATE stages\nSET state = $2":                                              "stage!",
		"WITH l AS (SELECT 1 FROM runs FOR UPDATE) UPDATE stages SET state = 'x'":    "run stage!",
		"INSERT INTO stages (id) VALUES ($1)":                                        "stage+",
		"LOCK TABLE ONLY public.runs IN SHARE ROW EXCLUSIVE MODE":                    "run",
		"DELETE FROM stages WHERE state = 'pending'":                                 "stage~",
		"UPDATE " + orderAnyTable + " SET x = 1":                                     "any~",
		"SELECT x FROM " + orderAnyTable + " FOR UPDATE":                             "any",
		"SELECT pg_advisory_xact_lock(hashtextextended('fishhawk:stage-order:', 0))": "order",
	} {
		if got := orderSteps(sql); got != want {
			t.Errorf("%q: %q, want %q", sql, got, want)
		}
	}
}
