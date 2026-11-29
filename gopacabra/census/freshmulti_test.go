package census

import (
	"testing"

	"golang.org/x/tools/go/ssa"
)

// P-NEW-02.5: свіжість результату-вказівника серед кількох результатів.
// Решта результатів (error, скаляри) на свіжість не впливає; той самий
// об'єкт в іншій позиції — втеча.
const freshMultiSrc = `package p

import "errors"

type T struct{ n int }

var (
	g   *T
	err = errors.New("e")
)

func NewT(fail bool) (*T, error) {
	if fail {
		return nil, err
	}
	return &T{n: 1}, nil
}

func wrapT(fail bool) (*T, error) {
	t, e := NewT(fail)
	if e != nil {
		return nil, e
	}
	return t, nil
}

func counted() (int, *T) { return 2, &T{} }

func retParam(t *T) (*T, error) { return t, nil }

func retGlobal() (*T, error) { return g, nil }

func mixed(c bool) (*T, error) {
	if c {
		return g, nil
	}
	return &T{}, nil
}

func twice() (*T, any) {
	t := &T{}
	return t, t
}

func stashed() (*T, error) {
	t := &T{}
	g = t
	return t, nil
}

func pair() (*T, *T) { return &T{}, &T{} }

func use(fail bool) int {
	t, e := NewT(fail)
	if e != nil {
		return 0
	}
	return t.n
}
`

func TestFreshMulti(t *testing.T) {
	for _, mode := range []ssa.BuilderMode{ssa.SanityCheckFunctions, ssa.SanityCheckFunctions | ssa.GlobalDebug} {
		pkg := buildOnePackage(t, "example.com/p", freshMultiSrc, mode)
		funcs := ssaFuncs(pkg)
		sums := packageSummaries(nil, funcs)
		tests := []struct {
			fn    string
			fresh bool
		}{
			{fn: "NewT", fresh: true},
			{fn: "wrapT", fresh: true},
			{fn: "counted", fresh: true},
			{fn: "retParam", fresh: false},
			{fn: "retGlobal", fresh: false},
			{fn: "mixed", fresh: false},
			{fn: "twice", fresh: false},
			{fn: "stashed", fresh: false},
			{fn: "pair", fresh: false}, // два результати-вказівники: позиція не одна
		}
		for _, tt := range tests {
			if got := sums[pkg.Func(tt.fn)].Fresh; got != tt.fresh {
				t.Errorf("mode %v: packageSummaries(%s).Fresh = %v, want %v", mode, tt.fn, got, tt.fresh)
			}
		}

		p := PlaceAll(funcs)
		for _, block := range pkg.Func("NewT").Blocks {
			for _, instr := range block.Instrs {
				if alloc, ok := instr.(*ssa.Alloc); ok && alloc.Heap {
					if _, ok := p.Counted[alloc]; !ok {
						t.Errorf("mode %v: PlaceAll(NewT) %v not counted, want AllocCounted", mode, alloc)
					}
				}
			}
		}
		// Викликач бере результат через Extract #0 і ставить Dec після
		// останнього вживання.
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
