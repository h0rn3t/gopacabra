package cl

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/gopacabra/census"
	"github.com/xgo-dev/llvm"
	gossa "golang.org/x/tools/go/ssa"
)

// TestGopacabraBuildSummary — P3.3: виклик функції з тілом у тій самій програмі
// і зведенням «позичає» звільняє об'єкт після останнього використання викликача.
// Виклик функції без тіла об'єкт не звільняє.
func TestGopacabraBuildSummary(t *testing.T) {
	t.Cleanup(func() { census.PublishProgram(nil, nil) })
	lib, app, appFile := buildGopacabraSummaryProgram(t)
	gone := lib.Func("Gone")
	if gone == nil || gone.Blocks == nil {
		t.Fatal("Gone не має тіла до стирання")
	}
	gone.Blocks = nil
	census.PublishProgram(app.Prog, nil)

	prog := newLLSSAProg(t)
	t.Cleanup(prog.Dispose)
	ret, _, err := NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, app, []*ast.File{appFile}, nil, false,
		Options{GopacabraFree: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	mod := ret.Module()
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	borrow := mustNamedFunction(t, mod, "example.com/app.UseBorrow").String()
	if frees := accountedFrees(borrow); frees == 0 {
		t.Errorf("app.UseBorrow accounted frees = 0, want a free after the last use")
	}
	for _, name := range []string{"example.com/app.UseStash", "example.com/app.UseGone"} {
		body := mustNamedFunction(t, mod, name).String()
		if frees := accountedFrees(body); frees != 0 {
			t.Errorf("%s accounted frees = %d, want 0", name, frees)
		}
	}
}

func accountedFrees(ir string) int {
	return strings.Count(ir, "runtime.FreeAccounted") + strings.Count(ir, "runtime.DecAccounted")
}

// TestGopacabraStaticOutside — P4.1: місце static у пакеті поза main отримує
// FreeAccounted після PublishProgram. Невідомий виклик його не отримує.
// Місце rc-local лишається на DecAccounted. Місце static у main теж
// отримує FreeAccounted.
func TestGopacabraStaticOutside(t *testing.T) {
	t.Cleanup(func() { census.PublishProgram(nil, nil) })
	lib, libFile, app, appFile := buildGopacabraStaticOutsideProgram(t)
	census.PublishProgram(app.Prog, nil)

	prog := newLLSSAProg(t)
	t.Cleanup(prog.Dispose)
	compile := func(pkg *gossa.Package, file *ast.File) llvm.Module {
		t.Helper()
		ret, _, err := NewPackageExWithEmbedMetaOptions(
			prog, nil, nil, nil, pkg, []*ast.File{file}, nil, false,
			Options{GopacabraFree: true},
		)
		if err != nil {
			t.Fatal(err)
		}
		mod := ret.Module()
		if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
			t.Fatal(err)
		}
		return mod
	}
	libMod := compile(lib, libFile)
	appMod := compile(app, appFile)

	checks := []struct {
		mod      llvm.Module
		fn       string
		wantFree int
		wantDec  int
	}{
		{libMod, "example.com/lib.Static", 1, 0},
		{libMod, "example.com/lib.Held", 0, 0},
		// Два купові Alloc (слот і new(int)) лишаються на DecAccounted.
		// FreeAccounted тут — значення замикання без розміру кореня, не ці 8 байтів.
		{libMod, "example.com/lib.Closure", 1, 2},
		{appMod, "main.staticNew", 1, 0},
	}
	for _, check := range checks {
		body := mustNamedFunction(t, check.mod, check.fn).String()
		if got := strings.Count(body, "runtime.FreeAccounted"); got != check.wantFree {
			t.Errorf("%s runtime.FreeAccounted count = %d, want %d", check.fn, got, check.wantFree)
		}
		if got := strings.Count(body, "runtime.DecAccounted"); got != check.wantDec {
			t.Errorf("%s runtime.DecAccounted count = %d, want %d", check.fn, got, check.wantDec)
		}
		if check.fn == "example.com/lib.Closure" && !strings.Contains(body, ", i64 0, i32 0)") {
			t.Errorf("%s FreeAccounted = sized call, want only the zero-size closure value", check.fn)
		}
	}
}

func buildGopacabraStaticOutsideProgram(t *testing.T) (lib *gossa.Package, libFile *ast.File, app *gossa.Package, appFile *ast.File) {
	t.Helper()
	const libSrc = `package lib

func Static() int {
	p := new(int)
	*p = 1
	return *p
}

func Held(f func(*int)) int {
	p := new(int)
	*p = 1
	f(p)
	return *p
}

func Closure() int {
	p := new(int)
	*p = 1
	read := func() int { return *p }
	return read() + *p
}
`
	const appSrc = `package main

import "example.com/lib"

func staticNew() int {
	p := new(int)
	*p = 1
	return *p
}

func main() {
	_ = staticNew()
	_ = lib.Static()
}
`
	fset := token.NewFileSet()
	parse := func(name, src string) *ast.File {
		t.Helper()
		file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	libFile = parse("lib.go", libSrc)
	appFile = parse("main.go", appSrc)
	prog := gossa.NewProgram(fset, gossa.SanityCheckFunctions|gossa.InstantiateGenerics)
	check := func(path, name string, file *ast.File, imp types.Importer) (*types.Package, *types.Info) {
		t.Helper()
		info := &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Defs:       map[*ast.Ident]types.Object{},
			Uses:       map[*ast.Ident]types.Object{},
			Implicits:  map[ast.Node]types.Object{},
			Scopes:     map[ast.Node]*types.Scope{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		pkg := types.NewPackage(path, name)
		if err := types.NewChecker(&types.Config{Importer: imp}, fset, pkg, info).Files([]*ast.File{file}); err != nil {
			t.Fatal(err)
		}
		return pkg, info
	}
	libTypes, libInfo := check("example.com/lib", "lib", libFile, nil)
	lib = prog.CreatePackage(libTypes, []*ast.File{libFile}, libInfo, true)
	appTypes, appInfo := check("example.com/cmd", "main", appFile, importerFunc(func(path string) (*types.Package, error) {
		if path == "example.com/lib" {
			return libTypes, nil
		}
		return nil, fmt.Errorf("missing package %s", path)
	}))
	app = prog.CreatePackage(appTypes, []*ast.File{appFile}, appInfo, true)
	prog.Build()
	return lib, libFile, app, appFile
}

func buildGopacabraSummaryProgram(t *testing.T) (lib, app *gossa.Package, appFile *ast.File) {
	t.Helper()
	const libSrc = `package lib

var held *int

func Borrow(p *int) { _ = *p }

func Stash(p *int) { held = p }

func Gone(p *int) { _ = *p }
`
	const appSrc = `package app

import "example.com/lib"

func UseBorrow() int {
	p := new(int)
	*p = 1
	lib.Borrow(p)
	return *p
}

func UseStash() int {
	p := new(int)
	*p = 1
	lib.Stash(p)
	return *p
}

func UseGone() int {
	p := new(int)
	*p = 1
	lib.Gone(p)
	return *p
}
`
	fset := token.NewFileSet()
	parse := func(name, src string) *ast.File {
		t.Helper()
		file, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	libFile := parse("lib.go", libSrc)
	appFile = parse("app.go", appSrc)
	prog := gossa.NewProgram(fset, gossa.SanityCheckFunctions|gossa.InstantiateGenerics)
	check := func(path, name string, file *ast.File, imp types.Importer) (*types.Package, *types.Info) {
		t.Helper()
		info := &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Defs:       map[*ast.Ident]types.Object{},
			Uses:       map[*ast.Ident]types.Object{},
			Implicits:  map[ast.Node]types.Object{},
			Scopes:     map[ast.Node]*types.Scope{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
		}
		pkg := types.NewPackage(path, name)
		if err := types.NewChecker(&types.Config{Importer: imp}, fset, pkg, info).Files([]*ast.File{file}); err != nil {
			t.Fatal(err)
		}
		return pkg, info
	}
	libTypes, libInfo := check("example.com/lib", "lib", libFile, nil)
	lib = prog.CreatePackage(libTypes, []*ast.File{libFile}, libInfo, true)
	appTypes, appInfo := check("example.com/app", "app", appFile, importerFunc(func(path string) (*types.Package, error) {
		if path == "example.com/lib" {
			return libTypes, nil
		}
		return nil, fmt.Errorf("missing package %s", path)
	}))
	app = prog.CreatePackage(appTypes, []*ast.File{appFile}, appInfo, true)
	prog.Build()
	return lib, app, appFile
}

// TestGopacabraFreshInvoke — P12.5.5.6: виклик методу інтерфейсу свіжий, коли
// свіжі всі реалізації методу в опублікованій програмі (форма database/sql
// ctxDriverQuery). Викликач, що лише читає r.(*rows), ставить DecAccounted на
// слово даних з розміром rows — і за ctxDriverQuery, і за прямим викликом
// методу; ctxDriverQuery, яка результат повертає, — ні.
func TestGopacabraFreshInvoke(t *testing.T) {
	const src = `package foo

import "errors"

type Rows interface{ Close() error }

type rows struct {
	n, m  int
	reuse bool
}

func (r *rows) Close() error {
	r.reuse = false
	return nil
}

var bad = errors.New("bad")

func newRows(n int) (*rows, error) {
	if n < 0 {
		return nil, bad
	}
	return &rows{n: n}, nil
}

type QueryerContext interface{ QueryContext(q string) (Rows, error) }

type Queryer interface{ Query(q string) (Rows, error) }

type conn struct{}

func (c *conn) query(q string) (Rows, error) {
	r, err := newRows(len(q))
	if err != nil {
		return nil, err
	}
	return r, nil
}

func (c *conn) QueryContext(q string) (Rows, error) { return c.query(q) }

func (c *conn) Query(q string) (Rows, error) { return c.query(q) }

func ctxDriverQuery(qc QueryerContext, qr Queryer, q string) (Rows, error) {
	if qc != nil {
		return qc.QueryContext(q)
	}
	return qr.Query(q)
}

func use(qc QueryerContext) int {
	r, err := ctxDriverQuery(qc, nil, "abc")
	if err != nil {
		return -1
	}
	return r.(*rows).m + r.(*rows).n
}

func direct(qc QueryerContext) int {
	r, err := qc.QueryContext("abcd")
	if err != nil {
		return -1
	}
	return r.(*rows).m + r.(*rows).n
}

var _ = Queryer(&conn{})
`
	t.Cleanup(func() { census.PublishProgram(nil, nil) })
	ssaPkg, _, files := buildGoSSAPkg(t, src)
	census.PublishProgram(ssaPkg.Prog, nil)
	prog := newLLSSAProg(t)
	t.Cleanup(prog.Dispose)
	ret, _, err := NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, ssaPkg, files, nil, false,
		Options{GopacabraFree: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	mod := ret.Module()
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"foo.use", "foo.direct"} {
		body := mustNamedFunction(t, mod, name).String()
		sized := 0
		for line := range strings.Lines(body) {
			if strings.Contains(line, "runtime.DecAccounted") && strings.Contains(line, ", i64 24)") {
				sized++
			}
		}
		if sized == 0 {
			t.Errorf("%s has no runtime.DecAccounted of 24 bytes (rows)\n%s", name, body)
		}
	}
	if got := strings.Count(mustNamedFunction(t, mod, "foo.ctxDriverQuery").String(), "runtime.DecAccounted"); got != 0 {
		t.Errorf("foo.ctxDriverQuery runtime.DecAccounted count = %d, want 0", got)
	}
}
