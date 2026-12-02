package census

import (
	"testing"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// P12.5.5.6: виклик методу інтерфейсу свіжий, якщо свіжі всі реалізації методу
// в програмі й динамічний тип у них один. Форма database/sql ctxDriverQuery:
// queryerCtx.QueryContext чи queryer.Query, реалізовані conn драйвера sqlite.
const freshInvokeSrc = `package p

import "errors"

type Rows interface {
	Close() error
	Next() bool
}

type rows struct {
	n    int
	done bool
}

func (r *rows) Close() error {
	r.done = true
	return nil
}

func (r *rows) Next() bool { return !r.done }

type other struct{ n int }

func (o *other) Close() error { return nil }
func (o *other) Next() bool  { return false }

var (
	errBad = errors.New("bad")
	gr     Rows
)

func newRows(n int) (*rows, error) {
	if n < 0 {
		return nil, errBad
	}
	return &rows{n: n}, nil
}

type QueryerContext interface {
	QueryContext(q string) (Rows, error)
}

type Queryer interface {
	Query(q string) (Rows, error)
}

type conn struct{ closed bool }

func (c *conn) query(q string) (Rows, error) {
	r, err := newRows(len(q))
	if err != nil {
		return nil, err
	}
	return r, nil
}

func (c *conn) QueryContext(q string) (Rows, error) { return c.query(q) }

func (c *conn) Query(q string) (Rows, error) { return c.query(q) }

// ctxDriverQuery — форма database/sql sql.go:2028.
func ctxDriverQuery(qc QueryerContext, qr Queryer, q string) (Rows, error) {
	if qc != nil {
		return qc.QueryContext(q)
	}
	if q == "" {
		return nil, errBad
	}
	return qr.Query(q)
}

// Метод з отримувачем-значенням: у множинах методів vconn і *vconn одне тіло.
type Picker interface{ Pick() (Rows, error) }

type vconn struct{ n int }

func (v vconn) Pick() (Rows, error) { return &rows{n: v.n}, nil }

func viaPicker(p Picker) (Rows, error) { return p.Pick() }

// Одна з реалізацій кладе результат у глобальну змінну.
type Lister interface{ List() (Rows, error) }

type keeper struct{}

func (k *keeper) List() (Rows, error) {
	r := &rows{}
	gr = r
	return r, nil
}

func (c *conn) List() (Rows, error) { return c.query("l") }

func viaLister(l Lister) (Rows, error) { return l.List() }

// Реалізації дають різні динамічні типи.
type Opener interface{ Open() (Rows, error) }

type alt struct{}

func (a *alt) Open() (Rows, error) { return &other{}, nil }

func (c *conn) Open() (Rows, error) { return c.query("o") }

func viaOpener(o Opener) (Rows, error) { return o.Open() }

// Реалізація, просунута з вбудованого поля-інтерфейсу: тіла немає.
type Fetcher interface{ Fetch() (Rows, error) }

type fwd struct{ Fetcher }

func (c *conn) Fetch() (Rows, error) { return c.query("f") }

var gf Fetcher = fwd{}

func viaFetcher(f Fetcher) (Rows, error) { return f.Fetch() }

// Методу не реалізує жоден тип.
type Maker interface{ Make() (Rows, error) }

func viaMaker(m Maker) (Rows, error) { return m.Make() }

func use(qc QueryerContext, qr Queryer) int {
	r, err := ctxDriverQuery(qc, qr, "abc")
	if err != nil {
		return 0
	}
	return r.(*rows).n
}

func direct(qc QueryerContext) int {
	r, err := qc.QueryContext("abcd")
	if err != nil {
		return 0
	}
	return r.(*rows).n
}

var _, _, _ = Queryer(&conn{}), Picker(vconn{}), Lister(&keeper{})
var _ = Opener(&alt{})
`

func TestFreshInvoke(t *testing.T) {
	t.Cleanup(func() { PublishProgram(nil, nil) })
	for _, mode := range []ssa.BuilderMode{ssa.SanityCheckFunctions, ssa.SanityCheckFunctions | ssa.GlobalDebug} {
		pkg := buildOnePackage(t, "example.com/p", freshInvokeSrc, mode)
		var funcs []*ssa.Function
		for fn := range ssautil.AllFunctions(pkg.Prog) {
			if fn.Pkg == pkg {
				funcs = append(funcs, fn)
			}
		}

		// Без зведень програми множина реалізацій невідома.
		PublishProgram(nil, nil)
		if fn := pkg.Func("ctxDriverQuery"); packageSummaries(nil, funcs)[fn].Fresh {
			t.Errorf("mode %v, без програми: packageSummaries(%s).Fresh = true, want false", mode, fn)
		}

		PublishProgram(pkg.Prog, nil)
		sums := packageSummaries(nil, funcs)
		tests := []struct {
			fn    *ssa.Function
			fresh bool
		}{
			{fn: pkg.Func("ctxDriverQuery"), fresh: true},
			{fn: pkg.Func("viaPicker"), fresh: true},
			{fn: pkg.Func("viaLister"), fresh: false},  // keeper.List кладе результат у глобальну змінну
			{fn: pkg.Func("viaOpener"), fresh: false},  // *rows і *other
			{fn: pkg.Func("viaFetcher"), fresh: false}, // fwd.Fetch — метод поля-інтерфейсу
			{fn: pkg.Func("viaMaker"), fresh: false},   // реалізацій немає
		}
		for _, tt := range tests {
			if got := sums[tt.fn].Fresh; got != tt.fresh {
				t.Errorf("mode %v: packageSummaries(%s).Fresh = %v, want %v", mode, tt.fn, got, tt.fresh)
			}
		}

		p := PlaceAll(funcs)
		for _, name := range []string{"use", "direct"} {
			var site *ssa.Extract
			for _, block := range pkg.Func(name).Blocks {
				for _, instr := range block.Instrs {
					if ext, ok := instr.(*ssa.Extract); ok && ext.Index == 0 {
						site = ext
					}
				}
			}
			if site == nil {
				t.Fatalf("mode %v: %s has no Extract #0", mode, name)
			}
			if _, ok := p.Counted[site]; !ok {
				t.Errorf("mode %v: PlaceAll(%s) %v not counted, want the fresh result owned by the caller", mode, name, site)
			}
			if len(p.DecUses[site]) == 0 {
				t.Errorf("mode %v: PlaceAll(%s) %v has no Dec users", mode, name, site)
			}
		}
	}
}
