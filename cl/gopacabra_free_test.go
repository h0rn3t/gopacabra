package cl

import (
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llvm"
)

// TestGopacabraStaticFree — FileCheck-еквівалент P1.3: виклик runtime.Free є у
// функції з місцем static і відсутній у функції з місцем rc-local.
func TestGopacabraStaticFree(t *testing.T) {
	const src = `package foo

import "fmt"

func staticNew() int {
	p := new(int)
	*p = 1
	return *p
}

func staticJoin(cond bool) int {
	p := new(int)
	if cond {
		*p = 1
	} else {
		*p = 2
	}
	return *p
}

func escaped() *int {
	p := new(int)
	return p
}

func stacked() int {
	var x int
	x = 1
	return x
}

func printed() {
	p := new(int)
	fmt.Println(p)
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	frees := map[string]int{
		"foo.staticNew":  1,
		"foo.staticJoin": 1,
		"foo.escaped":    0,
		"foo.stacked":    0,
		"foo.printed":    0,
	}
	for name, want := range frees {
		got := strings.Count(mustNamedFunction(t, mod, name).String(), "runtime.Free")
		if got != want {
			t.Errorf("%s runtime.Free count = %d, want %d", name, got, want)
		}
	}

	off := compileGopacabraFree(t, src, false)
	if got := strings.Count(mustNamedFunction(t, off, "foo.staticNew").String(), "runtime.Free"); got != 0 {
		t.Errorf("GopacabraFree false: foo.staticNew runtime.Free count = %d, want 0", got)
	}
}

func TestGopacabraFreeBranchAllocDominates(t *testing.T) {
	const src = `package foo

func branch(cond bool) int {
	var p *int
	if cond {
		p = new(int)
		*p = 1
	} else {
		p = new(int)
		*p = 2
	}
	return *p
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
}

func compileGopacabraFree(t *testing.T, src string, free bool) llvm.Module {
	t.Helper()
	ssaPkg, _, files := buildGoSSAPkg(t, src)
	prog := newLLSSAProg(t)
	t.Cleanup(prog.Dispose)
	pkg, _, err := NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, ssaPkg, files, nil, false,
		Options{GopacabraFree: free},
	)
	if err != nil {
		t.Fatal(err)
	}
	return pkg.Module()
}

// TestGopacabraFreeBytes — P1.5: місце static отримує облік розміру і
// FreeAccounted, місце rc-local лише облік, стек не обліковується.
func TestGopacabraFreeBytes(t *testing.T) {
	const src = `package foo

func staticNew() int {
	p := new([8]byte)
	p[0] = 1
	return int(p[0])
}

func escaped() *[8]byte {
	p := new([8]byte)
	p[0] = 7
	return p
}

func stacked() int {
	var x [8]byte
	x[0] = 1
	return int(x[0])
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	static := mustNamedFunction(t, mod, "foo.staticNew").String()
	if !strings.Contains(static, "runtime.NoteAlloc") {
		t.Errorf("foo.staticNew IR = missing runtime.NoteAlloc, want a call")
	}
	if !strings.Contains(static, "runtime.FreeAccounted") {
		t.Errorf("foo.staticNew IR = missing runtime.FreeAccounted, want a call")
	}
	escaped := mustNamedFunction(t, mod, "foo.escaped").String()
	if !strings.Contains(escaped, "runtime.NoteAlloc") {
		t.Errorf("foo.escaped IR = missing runtime.NoteAlloc, want a call")
	}
	if strings.Contains(escaped, "runtime.FreeAccounted") {
		t.Errorf("foo.escaped IR contains runtime.FreeAccounted, want none")
	}
	stacked := mustNamedFunction(t, mod, "foo.stacked").String()
	if strings.Contains(stacked, "runtime.NoteAlloc") || strings.Contains(stacked, "runtime.FreeAccounted") {
		t.Errorf("foo.stacked IR accounted a stack allocation, want neither call")
	}

	off := compileGopacabraFree(t, src, false)
	if got := mustNamedFunction(t, off, "foo.staticNew").String(); strings.Contains(got, "runtime.NoteAlloc") || strings.Contains(got, "runtime.FreeAccounted") {
		t.Errorf("GopacabraFree false: foo.staticNew IR accounted an allocation, want neither call")
	}
}

func TestGopacabraFreeStoredPointerStaysLive(t *testing.T) {
	const src = `package foo

type extra struct{ next *int }
type head struct{ extra *extra }

func grow(h *head) {
	if h.extra == nil {
		h.extra = new(extra)
	}
	h.extra.next = new(int)
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	got := strings.Count(mustNamedFunction(t, mod, "foo.grow").String(), "runtime.Free")
	if got != 0 {
		t.Errorf("foo.grow runtime.Free count = %d, want 0", got)
	}
}

func TestGopacabraRCLocal(t *testing.T) {
	const src = `package foo

var g *int

func closureUse() int {
	p := new(int)
	*p = 1
	f := func() int { return *p }
	return f() + *p
}

func shared() int {
	p := new(int)
	*p = 1
	g = p
	return *p
}

func unknown(f func(*int)) int {
	p := new(int)
	*p = 1
	f(p)
	return *p
}

func staticNew() int {
	p := new(int)
	*p = 1
	return *p
}

func interior(sink func(*int)) int {
	s := &struct{ f int }{f: 1}
	sink(&s.f)
	return s.f
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	base := mustNamedFunction(t, mod, "foo.closureUse").String()
	// Замикання захоплює змінну: SSA тримає два купові Alloc, слот і new(int).
	if got := strings.Count(base, "runtime.DecAccounted"); got != 2 {
		t.Errorf("foo.closureUse runtime.DecAccounted count = %d, want 2", got)
	}
	if !strings.Contains(base, "runtime.AllocCounted") {
		t.Errorf("foo.closureUse IR = missing runtime.AllocCounted, want a call")
	}
	for _, name := range []string{"foo.shared", "foo.unknown", "foo.staticNew", "foo.interior"} {
		body := mustNamedFunction(t, mod, name).String()
		if got := strings.Count(body, "runtime.DecAccounted"); got != 0 {
			t.Errorf("%s runtime.DecAccounted count = %d, want 0", name, got)
		}
	}
	static := mustNamedFunction(t, mod, "foo.staticNew").String()
	if !strings.Contains(static, "runtime.FreeAccounted") {
		t.Errorf("foo.staticNew IR = missing runtime.FreeAccounted, want a call")
	}
	off := compileGopacabraFree(t, src, false)
	if got := strings.Count(mustNamedFunction(t, off, "foo.closureUse").String(), "runtime.DecAccounted"); got != 0 {
		t.Errorf("GopacabraFree false: foo.closureUse runtime.DecAccounted count = %d, want 0", got)
	}
}

// TestGopacabraImplicit — P5.1: доведене місце append, конкатенації або
// перетворення рядка отримує той самий облік, що й володіння v1.
func TestGopacabraImplicit(t *testing.T) {
	const src = `package foo

func staticConcat(a, b string) int {
	s := a + b
	return len(s)
}

func staticAppend(s, extra []int) int {
	s = append(s, extra...)
	return len(s)
}

func staticConvert(b []byte) int {
	s := string(b)
	return len(s)
}

func aliasAppend(extra []int) int {
	a := make([]int, 1, 8)
	b := a
	a = append(a, extra...)
	return len(a) + len(b)
}

func unknownConcat(a, b string, f func(string)) int {
	s := a + b
	f(s)
	return len(s)
}

func closureOnly(s string) int {
	read := func() int { return len(s) }
	return read() + len(s)
}

func localConcat(a, b string) int {
	s := a + b
	read := func() int { return len(s) }
	return read() + len(s)
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"foo.staticConcat", "foo.staticAppend", "foo.staticConvert"} {
		body := mustNamedFunction(t, mod, name).String()
		if got := strings.Count(body, "runtime.FreeAccounted"); got == 0 {
			t.Errorf("%s runtime.FreeAccounted count = 0, want at least 1", name)
		}
		if got := strings.Count(body, "runtime.DecAccounted"); got != 0 {
			t.Errorf("%s runtime.DecAccounted count = %d, want 0", name, got)
		}
		// P5.2: довжина результату, не константа 0.
		if strings.Contains(body, ", i64 0, i32 0)") {
			t.Errorf("%s FreeAccounted size = 0, want the allocated byte count", name)
		}
	}
	for _, name := range []string{"foo.aliasAppend", "foo.unknownConcat"} {
		body := mustNamedFunction(t, mod, name).String()
		if got := strings.Count(body, "runtime.FreeAccounted"); got != 0 {
			t.Errorf("%s runtime.FreeAccounted count = %d, want 0", name, got)
		}
		if got := strings.Count(body, "runtime.DecAccounted"); got != 0 {
			t.Errorf("%s runtime.DecAccounted count = %d, want 0", name, got)
		}
	}
	closure := mustNamedFunction(t, mod, "foo.closureOnly").String()
	local := mustNamedFunction(t, mod, "foo.localConcat").String()
	if got, base := strings.Count(local, "runtime.AllocCounted"), strings.Count(closure, "runtime.AllocCounted"); got <= base {
		t.Errorf("foo.localConcat runtime.AllocCounted count = %d, want more than foo.closureOnly %d", got, base)
	}
	if got, base := strings.Count(local, "runtime.DecAccounted"), strings.Count(closure, "runtime.DecAccounted"); got <= base {
		t.Errorf("foo.localConcat runtime.DecAccounted count = %d, want more than foo.closureOnly %d", got, base)
	}

	off := compileGopacabraFree(t, src, false)
	if got := strings.Count(mustNamedFunction(t, off, "foo.staticConcat").String(), "runtime.FreeAccounted"); got != 0 {
		t.Errorf("GopacabraFree false: foo.staticConcat runtime.FreeAccounted count = %d, want 0", got)
	}
}

// TestGopacabraAppendUnaccounted: append, буфер якого не підраховується і не
// звільняється, обліковує 0 байтів, тож виклику NoteAlloc не має
// (regexp/exec.go:307, 1.36 млрд викликів на regex-redux).
func TestGopacabraAppendUnaccounted(t *testing.T) {
	const src = `package foo

type machine struct{ pool []*int }

func (m *machine) put(t *int) { m.pool = append(m.pool, t) }

func staticAppend(s, extra []int) int {
	s = append(s, extra...)
	return len(s)
}
`
	mod := compileGopacabraStack(t, src, true) // масив аргументів append — на стеку, як під тегом gopacabra
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	if body := mustNamedFunction(t, mod, "foo.(*machine).put").String(); strings.Contains(body, "runtime.NoteAlloc") {
		t.Errorf("foo.(*machine).put has NoteAlloc, want none for an unaccounted append:\n%s", body)
	}
	if body := mustNamedFunction(t, mod, "foo.staticAppend").String(); !strings.Contains(body, "runtime.NoteAlloc") {
		t.Errorf("foo.staticAppend has no NoteAlloc, want the freed buffer accounted:\n%s", body)
	}
}

func TestGopacabraCyclic(t *testing.T) {
	const src = `package foo

type node struct {
	next *node
	val  int
}

var sink *node

func use(n *node) { _ = n.val }

func localRing() int {
	a := &node{val: 1}
	b := &node{val: 2}
	a.next = b
	b.next = a
	return a.val + b.next.val
}

func unknownRing(f func(*node)) int {
	a := &node{val: 1}
	b := &node{val: 2}
	a.next = b
	b.next = a
	f(a)
	return b.val
}

func goRing() {
	a := &node{}
	a.next = a
	go use(a)
}

func chanRing(ch chan *node) {
	a := &node{}
	a.next = a
	ch <- a
}

func globalRing() {
	a := &node{}
	a.next = a
	sink = a
}

func returnRing() *node {
	a := &node{}
	a.next = a
	return a
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	ring := mustNamedFunction(t, mod, "foo.localRing").String()
	for _, call := range []string{"runtime.AllocCounted", "runtime.Inc", "runtime.DecCyclic"} {
		if !strings.Contains(ring, call) {
			t.Errorf("foo.localRing has no %s", call)
		}
	}
	for _, name := range []string{"foo.unknownRing", "foo.goRing", "foo.chanRing", "foo.globalRing", "foo.returnRing"} {
		if got := strings.Count(mustNamedFunction(t, mod, name).String(), "runtime.DecCyclic"); got != 0 {
			t.Errorf("%s runtime.DecCyclic count = %d, want 0", name, got)
		}
	}
}

// TestGopacabraUncountedEscape: місце без DecAccounted не отримує слово лічильника.
// Інакше вказівник, що виходить із функції, вказує в середину блока malloc,
// і FreeAccounted у викликача (як для make(map) поверх runtime.makemap)
// звільняє не початок блока. Свіжий результат P6.5 слово має за задумом:
// його бере лише Dec викликача, а рантайм llgo свіжого результату не дає.
func TestGopacabraUncountedEscape(t *testing.T) {
	const src = `package foo

type box struct{ v int }

var sink *box

func returned() *box {
	b := new(box)
	b.v = 1
	sink = b
	return b
}

func joined(b *box) *box {
	if b == nil {
		b = new(box)
	}
	b.v = 1
	return b
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"foo.returned", "foo.joined"} {
		body := mustNamedFunction(t, mod, name).String()
		if strings.Contains(body, "runtime.AllocCounted") {
			t.Errorf("%s has runtime.AllocCounted, want a plain allocation", name)
		}
	}
}

// TestGopacabraPanicValueLives: значення panic виходить у recover, тож перед
// паніком воно не звільняється і лічильника не зменшує.
func TestGopacabraPanicValueLives(t *testing.T) {
	const src = `package foo

type E string

func boxed() {
	panic(E("boom"))
}

func pointer() {
	p := new(int)
	*p = 1
	panic(p)
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"foo.boxed", "foo.pointer"} {
		body := mustNamedFunction(t, mod, name).String()
		for _, call := range []string{"runtime.FreeAccounted", "runtime.DecAccounted"} {
			if strings.Contains(body, call) {
				t.Errorf("%s has %s before panic, want the value live", name, call)
			}
		}
	}
}

// TestGopacabraFresh — P6.6: свіжий результат NewTree належить викликачу.
// NewTree переміщує дітей у поля без Inc; викликач, що лише читає дерево,
// ставить DecCyclic, а той, хто його зберігає чи повертає, — ні.
func TestGopacabraFresh(t *testing.T) {
	const src = `package foo

type Tree struct {
	Left, Right *Tree
}

var g *Tree

func NewTree(depth int) *Tree {
	if depth > 0 {
		return &Tree{Left: NewTree(depth - 1), Right: NewTree(depth - 1)}
	}
	return &Tree{}
}

func local(depth int) int {
	a := NewTree(depth)
	if a.Left == nil {
		return 1
	}
	return 2
}

func childAfter(depth int) bool {
	a := NewTree(depth)
	l := a.Left
	return l != nil && l.Left == nil
}

func stashed(depth int) {
	g = NewTree(depth)
}

func returned(depth int) *Tree {
	return NewTree(depth)
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	newTree := mustNamedFunction(t, mod, "foo.NewTree").String()
	if !strings.Contains(newTree, "runtime.AllocCounted") {
		t.Error("foo.NewTree has no runtime.AllocCounted")
	}
	if strings.Contains(newTree, "runtime.Inc") {
		t.Error("foo.NewTree has runtime.Inc, want children moved into the fields")
	}
	// Викликач, що лише читає дерево, звільняє його регіон (P-NEW-05.4)
	// замість DecCyclic.
	for _, name := range []string{"foo.local", "foo.childAfter"} {
		if !strings.Contains(mustNamedFunction(t, mod, name).String(), "runtime.FreeRegion") {
			t.Errorf("%s has no runtime.FreeRegion", name)
		}
	}
	// Регіон звільняє все дерево разом, тож FreeRegion стоїть після останнього читання дитини.
	body := mustNamedFunction(t, mod, "foo.childAfter").String()
	if free, load := strings.Index(body, "runtime.FreeRegion"), strings.LastIndex(body, "load ptr"); free < load {
		t.Errorf("foo.childAfter runtime.FreeRegion at %d before the last child load at %d", free, load)
	}
	for _, name := range []string{"foo.stashed", "foo.returned"} {
		if got := strings.Count(mustNamedFunction(t, mod, name).String(), "runtime.DecCyclic"); got != 0 {
			t.Errorf("%s runtime.DecCyclic count = %d, want 0", name, got)
		}
	}
}

// TestGopacabraFreshMulti — P-NEW-02.5: свіжий результат-вказівник серед
// кількох. NewT виділяє об'єкт AllocCounted; викликач, що лише читає його,
// ставить DecAccounted, а той, хто зберігає чи повертає, — ні.
func TestGopacabraFreshMulti(t *testing.T) {
	const src = `package foo

import "errors"

type T struct{ n, m int }

var (
	g   *T
	bad = errors.New("bad")
)

func NewT(n int) (*T, error) {
	if n < 0 {
		return nil, bad
	}
	return &T{n: n}, nil
}

func local(n int) int {
	t, err := NewT(n)
	if err != nil {
		return -1
	}
	return t.n + t.m
}

func stashed(n int) {
	g, _ = NewT(n)
}

func returned(n int) (*T, error) {
	return NewT(n)
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mustNamedFunction(t, mod, "foo.NewT").String(), "runtime.AllocCounted") {
		t.Error("foo.NewT has no runtime.AllocCounted")
	}
	// Dec стоїть на обох виходах; на шляху без помилки — після останнього читання поля.
	body := mustNamedFunction(t, mod, "foo.local").String()
	if got := strings.Count(body, "runtime.DecAccounted"); got != 2 {
		t.Errorf("foo.local runtime.DecAccounted count = %d, want 2\n%s", got, body)
	}
	if dec, load := strings.LastIndex(body, "runtime.DecAccounted"), strings.LastIndex(body, "load i64"); dec < load {
		t.Errorf("foo.local last runtime.DecAccounted at %d before the last field load at %d\n%s", dec, load, body)
	}
	for _, name := range []string{"foo.stashed", "foo.returned"} {
		if got := strings.Count(mustNamedFunction(t, mod, name).String(), "runtime.DecAccounted"); got != 0 {
			t.Errorf("%s runtime.DecAccounted count = %d, want 0", name, got)
		}
	}
}

// TestGopacabraFreshNamed — P12.5.5.4: свіжий результат через комірку
// іменованого результату, яку захоплює defer-замикання (newRows драйвера
// sqlite). newRows виділяє rows AllocCounted, викликач, що лише читає,
// ставить DecAccounted.
func TestGopacabraFreshNamed(t *testing.T) {
	const src = `package foo

import "errors"

type rows struct {
	n    int
	done bool
}

var bad = errors.New("bad")

func (r *rows) Close() error {
	r.done = true
	return nil
}

func newRows(n int) (r *rows, err error) {
	r = &rows{}
	defer func() {
		if err != nil {
			r.Close()
			r = nil
		}
	}()
	if n < 0 {
		return r, bad
	}
	r.n = n
	return r, nil
}

func local(n int) int {
	r, err := newRows(n)
	if err != nil {
		return -1
	}
	return r.n
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mustNamedFunction(t, mod, "foo.newRows").String(), "runtime.AllocCounted") {
		t.Error("foo.newRows has no runtime.AllocCounted")
	}
	body := mustNamedFunction(t, mod, "foo.local").String()
	if dec, load := strings.LastIndex(body, "runtime.DecAccounted"), strings.LastIndex(body, "load i64"); dec < 0 || dec < load {
		t.Errorf("foo.local last runtime.DecAccounted at %d, want after the last field load at %d\n%s", dec, load, body)
	}
}

// TestGopacabraFreshIface — P12.5.5.5: свіжий результат-інтерфейс (форма
// stmt.query і conn.query драйвера sqlite). Викликач, що лише читає
// r.(*rows), ставить DecAccounted на слово даних інтерфейсу з розміром rows;
// connQuery, яка результат повертає, — ні.
func TestGopacabraFreshIface(t *testing.T) {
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

func query(n, parts int) (r Rows, err error) {
	defer func() {
		if r == nil && err == nil {
			r, err = newRows(0)
		}
	}()
	for i := 0; i < parts; i++ {
		err = func() error {
			if r != nil {
				r.Close()
			}
			var e error
			r, e = newRows(n + i)
			return e
		}()
		if err != nil {
			return nil, err
		}
	}
	if r != nil {
		r.(*rows).reuse = true
	}
	return r, nil
}

func connQuery(n int) (Rows, error) {
	r, err := query(n, 2)
	if err != nil {
		return nil, err
	}
	r.(*rows).reuse = false
	return r, nil
}

func local(n int) int {
	r, err := connQuery(n)
	if err != nil {
		return -1
	}
	return r.(*rows).m + r.(*rows).n
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mustNamedFunction(t, mod, "foo.newRows").String(), "runtime.AllocCounted") {
		t.Error("foo.newRows has no runtime.AllocCounted")
	}
	body := mustNamedFunction(t, mod, "foo.local").String()
	sized := 0
	for line := range strings.Lines(body) {
		if strings.Contains(line, "runtime.DecAccounted") && strings.Contains(line, ", i64 24)") {
			sized++
		}
	}
	if sized == 0 {
		t.Errorf("foo.local has no runtime.DecAccounted of 24 bytes (rows)\n%s", body)
	}
	if dec, load := strings.LastIndex(body, "runtime.DecAccounted"), strings.LastIndex(body, "load i64"); dec < load {
		t.Errorf("foo.local last runtime.DecAccounted at %d before the last field load at %d\n%s", dec, load, body)
	}
	// У query DecAccounted ставиться лише на комірки r і err; rows звідти виходить.
	if got := strings.Count(mustNamedFunction(t, mod, "foo.connQuery").String(), "runtime.DecAccounted"); got != 0 {
		t.Errorf("foo.connQuery runtime.DecAccounted count = %d, want 0", got)
	}
}

// TestGopacabraReadOnly — P6.7: виклик, що лише читає дерево (рекурсивний Count),
// DecCyclic не блокує; виклик, що пише в Left чужий вузол, — блокує.
func TestGopacabraReadOnly(t *testing.T) {
	const src = `package foo

type Tree struct {
	Left, Right *Tree
}

var g *Tree

func NewTree(depth int) *Tree {
	if depth > 0 {
		return &Tree{Left: NewTree(depth - 1), Right: NewTree(depth - 1)}
	}
	return &Tree{}
}

func (t *Tree) Count() int {
	if t.Left == nil {
		return 1
	}
	return 1 + t.Right.Count() + t.Left.Count()
}

func graft(t, n *Tree) { t.Left = n }

func counted(depth int) int {
	a := NewTree(depth)
	return a.Count()
}

func grafted(depth int) int {
	a := NewTree(depth)
	graft(a, g)
	return a.Count()
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	// Count лише читає, тож дерево counted — у регіоні (P-NEW-05.4).
	if !strings.Contains(mustNamedFunction(t, mod, "foo.counted").String(), "runtime.FreeRegion") {
		t.Error("foo.counted has no runtime.FreeRegion")
	}
	grafted := mustNamedFunction(t, mod, "foo.grafted").String()
	if strings.Contains(grafted, "runtime.DecCyclic") || strings.Contains(grafted, "runtime.FreeRegion") {
		t.Error("foo.grafted releases the tree, want it live after graft")
	}
}

// TestGopacabraLoopPlace: місце, визначене в тілі циклу, — новий об'єкт кожної
// ітерації, тож free і Dec стоять у тілі. Об'єкт, який phi несе в наступну
// ітерацію, лишається живим.
func TestGopacabraLoopPlace(t *testing.T) {
	const src = `package foo

type Tree struct {
	Left, Right *Tree
}

func NewTree(depth int) *Tree {
	if depth > 0 {
		return &Tree{Left: NewTree(depth - 1), Right: NewTree(depth - 1)}
	}
	return &Tree{}
}

func (t *Tree) Count() int {
	if t.Left == nil {
		return 1
	}
	return 1 + t.Right.Count() + t.Left.Count()
}

func trees(n, depth int) int {
	acc := 0
	for i := 0; i < n; i++ {
		a := NewTree(depth)
		acc += a.Count()
	}
	return acc
}

func ints(n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		p := new(int)
		*p = i
		acc += *p
	}
	return acc
}

func carried(n int) int {
	var prev *int
	acc := 0
	for i := 0; i < n; i++ {
		if prev != nil {
			acc += *prev
		}
		p := new(int)
		*p = i
		prev = p
	}
	return acc
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	// Дерево trees лише читають — його регіон звільняється в тілі циклу (P-NEW-05.4).
	if !strings.Contains(mustNamedFunction(t, mod, "foo.trees").String(), "runtime.FreeRegion") {
		t.Error("foo.trees has no runtime.FreeRegion in the loop body")
	}
	if !strings.Contains(mustNamedFunction(t, mod, "foo.ints").String(), "runtime.FreeAccounted") {
		t.Error("foo.ints has no runtime.FreeAccounted in the loop body")
	}
	body := mustNamedFunction(t, mod, "foo.carried").String()
	if strings.Contains(body, "runtime.FreeAccounted") || strings.Contains(body, "runtime.DecAccounted") {
		t.Error("foo.carried frees the object the next iteration reads")
	}
}

// TestGopacabraFreeEdgeDeath — P8.0: місце static, останнє використання якого
// в циклі або перед гілкою з раннім return, звільняється на вході блока,
// де значення вже мертве. Так помирає таблиця runtime.DecCyclic.
func TestGopacabraFreeEdgeDeath(t *testing.T) {
	const src = `package foo

func fill(t *[8]int, i int) { t[i&7] = i }

func loopLast(n int) int {
	var t [8]int
	fill(&t, n)
	acc := 0
	for i := 0; i < n; i++ {
		acc += t[i&7]
	}
	return acc
}

func earlyReturn(ok bool) int {
	var t [8]int
	fill(&t, 1)
	if !ok {
		return 0
	}
	return t[1]
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	frees := map[string]int{
		"foo.loopLast":    1,
		"foo.earlyReturn": 2,
	}
	for name, want := range frees {
		if got := accountedFrees(mustNamedFunction(t, mod, name).String()); got != want {
			t.Errorf("%s accounted frees = %d, want %d", name, got, want)
		}
	}
}

// TestGopacabraFreeMergeDeath — P-NEW-03.3: місце, мертве на вході блока злиття,
// звільняється на цьому вході, коли воно живе на виході кожного попередника
// (topBreak: break у голові циклу і в тілі, phi у блоці виходу), і на
// розщепленому ребрі, коли на одному з попередників воно вже мертве
// (ifUse: ребро з блока алокації в блок злиття; breakSet: break у голові і
// break з окремого блока, де місце звільнене на вході).
func TestGopacabraFreeMergeDeath(t *testing.T) {
	const src = `package foo

func fill(t *[8]int, i int) { t[i&7] = i }

func topBreak(n int) int {
	var flag [8]int
	acc := 0
	for i := 0; ; i++ {
		if i >= n {
			break
		}
		fill(&flag, i)
		acc += flag[i&7]
		if acc > 5 {
			break
		}
	}
	return acc
}

func breakSet(n int) int {
	var flag [8]int
	acc := 0
	for i := 0; ; i++ {
		if i >= n {
			break
		}
		fill(&flag, i)
		if flag[i&7] > 5 {
			acc = -1
			break
		}
		acc += flag[i&7]
	}
	return acc
}

func ifUse(n int) int {
	var t [8]int
	fill(&t, n)
	x := 0
	if n > 0 {
		x = t[1]
	}
	return x
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	frees := map[string]int{
		"foo.topBreak": 1,
		"foo.breakSet": 2,
		"foo.ifUse":    2,
	}
	for name, want := range frees {
		if got := accountedFrees(mustNamedFunction(t, mod, name).String()); got != want {
			t.Errorf("%s accounted frees = %d, want %d", name, got, want)
		}
	}
}

// TestGopacabraInteriorDec — P8.4: похідний вказівник, що лишається в функції
// бази, місця не блокує, і Dec стоїть після останнього вживання p := &s.f,
// а не після останнього s. Похідний вказівник, що повертається, Dec забирає.
func TestGopacabraInteriorDec(t *testing.T) {
	const src = `package foo

type S struct{ a, f int }

func interiorLast(n int) int {
	s := &S{a: n}
	get := func() int { return s.a }
	p := &s.f
	acc := get()
	for i := 0; i < n; i++ {
		*p += i
	}
	return acc + *p
}

func interiorReturned(n int) *int {
	s := &S{a: n}
	get := func() int { return s.a }
	_ = get()
	return &s.f
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	// S — 16 байтів; комірка змінної s — 8.
	decS := regexp.MustCompile(`runtime\.DecAccounted"\(ptr %\d+, i64 16\)`)
	body := mustNamedFunction(t, mod, "foo.interiorLast").String()
	decs := decS.FindAllStringIndex(body, -1)
	if len(decs) != 1 {
		t.Fatalf("foo.interiorLast Dec of S count = %d, want 1\n%s", len(decs), body)
	}
	if load := strings.LastIndex(body, "load i64, ptr"); decs[0][0] < load {
		t.Errorf("foo.interiorLast Dec of S at %d, want after the last load through p at %d\n%s", decs[0][0], load, body)
	}
	if body := mustNamedFunction(t, mod, "foo.interiorReturned").String(); decS.MatchString(body) {
		t.Errorf("foo.interiorReturned has Dec of S, want it live in the caller\n%s", body)
	}
}

// TestGopacabraFreshInterior — P8.5: викликач свіжого внутрішнього результату
// знаходить слово через Base і ставить один Dec на останньому живому шляху.
func TestGopacabraFreshInterior(t *testing.T) {
	const src = `package foo

type S struct{ a, f int }

type Node struct {
	Next *Node
	Val  int
}

func field() *int {
	x := &S{a: 1}
	return &x.f
}

func bytes(n int) []byte {
	buf := make([]byte, 64)
	buf[0] = 1
	return buf[:n]
}

func nodeVal() *int {
	x := new(Node)
	return &x.Val
}

func useField() int {
	p := field()
	return *p + 1
}

func useBytes(n int) int {
	b := bytes(n)
	return len(b) + cap(b)
}

func useNode() int {
	p := nodeVal()
	return *p
}

func keepField() *int {
	return field()
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"foo.field", "foo.bytes", "foo.nodeVal"} {
		if !strings.Contains(mustNamedFunction(t, mod, name).String(), "runtime.AllocCounted") {
			t.Errorf("%s has no runtime.AllocCounted", name)
		}
	}
	tests := []struct {
		fn  string
		dec *regexp.Regexp
	}{
		// S — 16 байтів, масив буфера — 64.
		{"foo.useField", regexp.MustCompile(`runtime\.DecAccounted"\(ptr %\d+, i64 16\)`)},
		{"foo.useBytes", regexp.MustCompile(`runtime\.DecAccounted"\(ptr %\d+, i64 64\)`)},
		{"foo.useNode", regexp.MustCompile(`runtime\.DecCyclic"\(`)},
	}
	for _, tt := range tests {
		body := mustNamedFunction(t, mod, tt.fn).String()
		if got := strings.Count(body, `runtime.Base"(`); got != 1 {
			t.Errorf("%s runtime.Base count = %d, want 1\n%s", tt.fn, got, body)
		}
		if got := len(tt.dec.FindAllString(body, -1)); got != 1 {
			t.Errorf("%s Dec count = %d, want 1\n%s", tt.fn, got, body)
		}
		if base, dec := strings.Index(body, `runtime.Base"(`), tt.dec.FindStringIndex(body); dec != nil && base > dec[0] {
			t.Errorf("%s runtime.Base at %d after Dec at %d\n%s", tt.fn, base, dec[0], body)
		}
	}
	body := mustNamedFunction(t, mod, "foo.keepField").String()
	if strings.Contains(body, "runtime.Base") || strings.Contains(body, "runtime.Dec") {
		t.Errorf("foo.keepField has Base or Dec, want the result live in its caller\n%s", body)
	}
}

// TestGopacabraDeferredIncSite — P-NEW-09.2: місце, яке бере defer, Dec не отримує
// і доживає до виходу. Inc перед викликом, що зберігає його, лишається, а
// верифікатор не відкидає функцію. Форми — (*net/http.Server).Serve і
// (*fasthttp.HostClient).AcquireConn.
func TestGopacabraDeferredIncSite(t *testing.T) {
	const src = `package foo

type Listener interface{ Accept() (int, error) }

type once struct{ Listener }

type Server struct{ ls map[*Listener]struct{} }

func (s *Server) track(ln *Listener, add bool) bool {
	if add {
		s.ls[ln] = struct{}{}
		return true
	}
	delete(s.ls, ln)
	return true
}

func (s *Server) Serve(l Listener) error {
	l = &once{Listener: l}
	if !s.track(&l, true) {
		return nil
	}
	defer s.track(&l, false)
	n, err := l.Accept()
	_ = n
	return err
}

type want struct{ ready chan struct{} }

type pool struct{ q []*want }

func (p *pool) queue(w *want) { p.q = append(p.q, w) }

func (p *pool) acquire() (err error) {
	w := &want{ready: make(chan struct{}, 1)}
	defer func() {
		if err != nil {
			w.ready = nil
		}
	}()
	p.queue(w)
	<-w.ready
	return nil
}
`
	mod := compileGopacabraFree(t, src, true)
	if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"foo.(*Server).Serve", "foo.(*pool).acquire"} {
		ir := mustNamedFunction(t, mod, name).String()
		if !strings.Contains(ir, "runtime.Inc") {
			t.Errorf("%s has no runtime.Inc before the storing call:\n%s", name, ir)
		}
	}
}
