package census

import (
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// P12.5.5.4: свіжий результат через комірку іменованого результату, яку
// захоплює defer-замикання (newRows драйвера sqlite). Функція пише в комірку
// власний об'єкт, замикання — лише nil, а виклик, що не тримає об'єкт
// (r.Close()), свіжості не забирає.
const freshNamedSrc = `package p

import "errors"

type conn struct {
	n    int
	wait any
}

func (c *conn) withWait(ctx any, f func() error) error {
	if ctx == nil {
		return f()
	}
	prev := c.wait
	c.wait = ctx
	defer func() { c.wait = prev }()
	return f()
}

func (c *conn) count() (int, error) {
	if c.n < 0 {
		return 0, errors.New("bad")
	}
	return c.n, nil
}

type rows struct {
	c       *conn
	ctx     any
	columns []int
	done    bool
}

func (r *rows) Close() error {
	return r.c.withWait(r.ctx, func() error {
		r.done = true
		return nil
	})
}

var (
	g  *rows
	gp **rows
)

func keep(r *rows) { g = r }

func read(r *rows) int { return len(r.columns) }

// newRows — форма sqlite rows.go:59.
func newRows(c *conn) (r *rows, err error) {
	r = &rows{c: c}
	defer func() {
		if err != nil {
			r.Close()
			r = nil
		}
	}()
	n, err := c.count()
	if err != nil {
		return nil, err
	}
	r.columns = make([]int, n)
	return r, nil
}

func borrowed(c *conn) (*rows, error) {
	r := &rows{c: c}
	if read(r) > 0 {
		return nil, errors.New("bad")
	}
	return r, nil
}

func kept(c *conn) (*rows, error) {
	r := &rows{c: c}
	keep(r)
	return r, nil
}

func deferGlobal(c *conn) (r *rows, err error) {
	r = &rows{c: c}
	defer func() {
		if err != nil {
			r = g
		}
	}()
	return r, nil
}

func deferLeak(c *conn) (r *rows, err error) {
	r = &rows{c: c}
	defer func() { g = r }()
	return r, nil
}

func deferKeep(c *conn) (r *rows, err error) {
	r = &rows{c: c}
	defer func() { keep(r) }()
	return r, nil
}

func goNil(c *conn) (r *rows, err error) {
	r = &rows{c: c}
	go func() { r = nil }()
	return r, nil
}

func cellAddr(c *conn) (r *rows, err error) {
	r = &rows{c: c}
	gp = &r
	return r, nil
}

func use(c *conn) int {
	r, err := newRows(c)
	if err != nil {
		return 0
	}
	return len(r.columns)
}
`

func TestFreshNamedResult(t *testing.T) {
	for _, mode := range []ssa.BuilderMode{ssa.SanityCheckFunctions, ssa.SanityCheckFunctions | ssa.GlobalDebug} {
		pkg := buildOnePackage(t, "example.com/p", freshNamedSrc, mode)
		// Замикання й методи теж у наборі, як у збірці cl.
		var funcs []*ssa.Function
		for fn := range ssautil.AllFunctions(pkg.Prog) {
			if fn.Pkg == pkg {
				funcs = append(funcs, fn)
			}
		}
		sums := packageSummaries(nil, funcs)
		tests := []struct {
			fn    string
			fresh bool
		}{
			{fn: "newRows", fresh: true},
			{fn: "borrowed", fresh: true},     // виклик лише читає об'єкт
			{fn: "kept", fresh: false},        // виклик зберігає об'єкт
			{fn: "deferGlobal", fresh: false}, // замикання пише в комірку чужий об'єкт
			{fn: "deferLeak", fresh: false},   // замикання виносить об'єкт
			{fn: "deferKeep", fresh: false},   // замикання віддає об'єкт виклику, що його зберігає
			{fn: "goNil", fresh: false},       // замикання — горутина, а не defer
			{fn: "cellAddr", fresh: false},    // адреса комірки тікає
		}
		for _, tt := range tests {
			if got := sums[pkg.Func(tt.fn)].Fresh; got != tt.fresh {
				t.Errorf("mode %v: packageSummaries(%s).Fresh = %v, want %v", mode, tt.fn, got, tt.fresh)
			}
		}

		p := PlaceAll(funcs)
		// Об'єкт rows виділяється AllocCounted.
		rowsType := pkg.Type("rows").Type()
		for _, block := range pkg.Func("newRows").Blocks {
			for _, instr := range block.Instrs {
				alloc, ok := instr.(*ssa.Alloc)
				if !ok || pointee(alloc.Type()) != rowsType {
					continue
				}
				if _, ok := p.Counted[alloc]; !ok {
					t.Errorf("mode %v: PlaceAll(newRows) %v not counted, want AllocCounted", mode, alloc)
				}
			}
		}
		var site *ssa.Extract
		for _, block := range pkg.Func("use").Blocks {
			for _, instr := range block.Instrs {
				if ext, ok := instr.(*ssa.Extract); ok && ext.Index == 0 {
					site = ext
				}
			}
		}
		if site == nil {
			t.Fatalf("mode %v: use has no Extract #0", mode)
		}
		if _, ok := p.Counted[site]; !ok {
			t.Errorf("mode %v: PlaceAll(use) %v not counted, want the fresh result owned by the caller", mode, site)
		}
		if len(p.DecUses[site]) == 0 {
			t.Errorf("mode %v: PlaceAll(use) %v has no Dec users", mode, site)
		}
	}
}
