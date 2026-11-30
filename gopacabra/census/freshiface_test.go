package census

import (
	"go/types"
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// P12.5.5.5: свіжий результат-інтерфейс (stmt.query і conn.query драйвера
// sqlite повертають driver.Rows зі свіжим *rows). Динамічний тип — один
// вказівник; defer-замикання і замикання, яке кличуть одразу, пишуть у
// комірку свіжий результат; r.Close() через інтерфейс лише позичає об'єкт.
const freshIfaceSrc = `package p

import "errors"

type Rows interface {
	Close() error
	Next() bool
}

type rows struct {
	n     int
	reuse bool
	done  bool
}

func (r *rows) Close() error {
	r.done = true
	return nil
}

func (r *rows) Next() bool { return !r.done }

type other struct{ n int }

func (o *other) Close() error { return nil }
func (o *other) Next() bool  { return false }

type kept struct{ n int }

var gk Rows

func (k *kept) Close() error {
	gk = k
	return nil
}
func (k *kept) Next() bool { return false }

var (
	errBad    = errors.New("bad")
	errCancel = errors.New("cancel")
	gr        Rows
)

func newRows(n int) (*rows, error) {
	if n < 0 {
		return nil, errBad
	}
	return &rows{n: n}, nil
}

type stmt struct {
	fast     bool
	canceled bool
	parts    int
}

// query — форма sqlite stmt.go:288.
func (s *stmt) query(n int) (r Rows, err error) {
	defer func() {
		if s.canceled {
			if r != nil {
				r.Close()
			}
			r, err = nil, errCancel
		} else if r == nil && err == nil {
			r, err = newRows(0)
		}
	}()
	if s.fast {
		if r, err = newRows(n); err != nil {
			return nil, err
		}
		r.(*rows).reuse = true
		return r, nil
	}
	for i := 0; i < s.parts; i++ {
		err = func() (err error) {
			if r != nil {
				r.Close()
			}
			if r, err = newRows(n + i); err != nil {
				return err
			}
			return nil
		}()
		if err != nil {
			if r != nil {
				r.Close()
			}
			return nil, err
		}
	}
	return r, nil
}

func (s *stmt) Close() error {
	if s.parts < 0 {
		return errBad
	}
	return nil
}

// connQuery — форма sqlite conn.go:1329.
func connQuery(n int, cached bool) (r Rows, err error) {
	s := &stmt{fast: cached, parts: 2}
	r, err = s.query(n)
	if err != nil {
		s.Close()
		return nil, err
	}
	if cached {
		r.(*rows).reuse = false
	}
	if err := s.Close(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func twoTypes(c bool) (Rows, error) {
	if c {
		return &other{}, nil
	}
	return &rows{}, nil
}

func stashed() (Rows, error) {
	var r Rows = &rows{}
	gr = r
	return r, nil
}

func keptByMethod() (Rows, error) {
	var r Rows = &kept{}
	r.Close()
	return r, nil
}

func closureAlloc() (r Rows, err error) {
	defer func() {
		if r == nil {
			r = &rows{}
		}
	}()
	return nil, nil
}

type myErr struct{ s string }

func (e *myErr) Error() string { return e.s }

func mkErr() error { return &myErr{s: "x"} }

func use(n int) int {
	r, err := connQuery(n, n%2 == 0)
	if err != nil {
		return 0
	}
	return r.(*rows).n
}
`

func TestFreshIfaceResult(t *testing.T) {
	for _, mode := range []ssa.BuilderMode{ssa.SanityCheckFunctions, ssa.SanityCheckFunctions | ssa.GlobalDebug} {
		pkg := buildOnePackage(t, "example.com/p", freshIfaceSrc, mode)
		var funcs []*ssa.Function
		for fn := range ssautil.AllFunctions(pkg.Prog) {
			if fn.Pkg == pkg {
				funcs = append(funcs, fn)
			}
		}
		stmtQuery := pkg.Prog.LookupMethod(types.NewPointer(pkg.Type("stmt").Type()), pkg.Pkg, "query")
		sums := packageSummaries(nil, funcs)
		tests := []struct {
			fn    *ssa.Function
			fresh bool
		}{
			{fn: stmtQuery, fresh: true},
			{fn: pkg.Func("connQuery"), fresh: true},
			{fn: pkg.Func("twoTypes"), fresh: false},     // два динамічні типи
			{fn: pkg.Func("stashed"), fresh: false},      // інтерфейс іде в глобальну змінну
			{fn: pkg.Func("keptByMethod"), fresh: false}, // метод через інтерфейс зберігає отримувача
			{fn: pkg.Func("closureAlloc"), fresh: false}, // об'єкт виділяє замикання
			{fn: pkg.Func("mkErr"), fresh: false},        // error не береться
		}
		for _, tt := range tests {
			if got := sums[tt.fn].Fresh; got != tt.fresh {
				t.Errorf("mode %v: packageSummaries(%s).Fresh = %v, want %v", mode, tt.fn, got, tt.fresh)
			}
		}

		p := PlaceAll(funcs)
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
		// Замикання stmt.query пишуть свіжий результат у комірку: Dec там немає.
		for _, fn := range stmtQuery.AnonFuncs {
			for _, block := range fn.Blocks {
				for _, instr := range block.Instrs {
					if users := p.DecUses[instr]; len(users) > 0 {
						t.Errorf("mode %v: PlaceAll(%s) %v has Dec users %v, want none", mode, fn, instr, users)
					}
				}
			}
		}
	}
}
