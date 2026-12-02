package census

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ssa"
)

// Свіжість, яку порахував PublishProgram для всієї програми. Функція і її
// викликач мусять бачити одне значення: викликач зменшує слово, яке пише
// лише AllocCounted функції.
var (
	freshProg *ssa.Program
	freshBy   map[*ssa.Function]bool
	builderBy map[*ssa.Function]bool
)

// freshResults повертає функції funcs зі свіжим результатом. Якщо
// PublishProgram уже порахував цю програму, значення береться звідти.
// lookup дає зведення параметрів викликів, що лише позичають об'єкт.
func freshResults(funcs []*ssa.Function, lookup func(*ssa.Function) *Summary) map[*ssa.Function]bool {
	programMu.Lock()
	prog, by := freshProg, freshBy
	programMu.Unlock()
	out := map[*ssa.Function]bool{}
	if prog != nil && len(funcs) > 0 && funcs[0] != nil && funcs[0].Prog == prog {
		for _, fn := range funcs {
			if by[fn] {
				out[fn] = true
			}
		}
		return out
	}
	for _, fn := range funcs {
		if freshCandidate(fn) {
			out[fn] = true
		}
	}
	// Найбільша нерухома точка: результат свіжий, доки кожен return
	// лишається власним об'єктом за поточним набором.
	for changed := true; changed; {
		changed = false
		for fn := range out {
			if !freshBody(fn, out, lookup) {
				delete(out, fn)
				changed = true
			}
		}
	}
	return out
}

func publishFresh(prog *ssa.Program, fresh, builders map[*ssa.Function]bool) {
	programMu.Lock()
	freshProg, freshBy, builderBy = prog, fresh, builders
	programMu.Unlock()
}

// FreshIndex повертає позицію результату, свіжість якого census рахує
// (P-NEW-02.5): єдиний результат-вказівник чи зріз (зріз — лише внутрішній)
// або єдиний результат-вказівник серед кількох, як у func NewX() (*X, error).
// Без вказівника — єдиний результат-інтерфейс, крім error (P12.5.5.5), як у
// func query() (driver.Rows, error). -1 — такої позиції немає.
func FreshIndex(sig *types.Signature) int {
	results := sig.Results()
	if results.Len() == 1 {
		t := results.At(0).Type()
		_, slice := t.Underlying().(*types.Slice)
		if slice || pointee(t) != nil || freshIfaceType(t) {
			return 0
		}
		return -1
	}
	if index := onlyResult(results, func(t types.Type) bool { return pointee(t) != nil }); index != -2 {
		return index
	}
	if index := onlyResult(results, freshIfaceType); index >= 0 {
		return index
	}
	return -1
}

// onlyResult повертає позицію єдиного результату, для якого match істинне;
// -1 — таких кілька, -2 — жодного.
func onlyResult(results *types.Tuple, match func(types.Type) bool) int {
	index := -2
	for i := range results.Len() {
		if !match(results.At(i).Type()) {
			continue
		}
		if index >= 0 {
			return -1
		}
		index = i
	}
	return index
}

// freshIfaceType: інтерфейс, який може бути свіжим результатом. error не
// береться: конструктори помилок — окремий клас, і поза ланцюгом Rows
// його ніхто не міряв.
func freshIfaceType(t types.Type) bool {
	return types.IsInterface(t) && !types.Identical(t, types.Universe.Lookup("error").Type())
}

// freshCandidate: тіло є, функція не узагальнена і не з рантайму llgo,
// і FreshIndex дає позицію. MakeMap, MakeChan і подібні викликача
// звільняються FreeAccounted з початку блока, тож рантайм слова не дає.
func freshCandidate(fn *ssa.Function) bool {
	if fn == nil || fn.Blocks == nil || fn.Pkg == nil || fn.TypeParams().Len() > 0 || fn.Origin() != nil {
		return false
	}
	path := fn.Pkg.Pkg.Path()
	if path == "github.com/xgo-dev/llgo/runtime" || strings.HasPrefix(path, "github.com/xgo-dev/llgo/runtime/") {
		return false
	}
	return FreshIndex(fn.Signature) >= 0
}

// freshBody: кожен return віддає власний об'єкт. Внутрішній результат не
// змішується з базовим, і всі його бази одного типу: викликач бере розмір
// і дескриптор з цього типу.
func freshBody(fn *ssa.Function, fresh map[*ssa.Function]bool, lookup func(*ssa.Function) *Summary) bool {
	interior := returnsInterior(fn)
	o := &owner{index: FreshIndex(fn.Signature), fresh: fresh, lookup: lookup}
	o.dynamic = fn.Signature.Results().At(o.index).Type()
	if types.IsInterface(o.dynamic) {
		// Викликач бере розмір з типу об'єкта: динамічний тип — один вказівник.
		if o.dynamic = ifaceDynamic(fn, map[*ssa.Function]bool{}); o.dynamic == nil {
			return false
		}
	}
	var base types.Type
	for _, ret := range returns(fn) {
		if !interior {
			if !o.result(ret.Results[o.index], map[ssa.Value]bool{}) {
				return false
			}
			continue
		}
		alloc := ownedInterior(ret.Results[0], fresh)
		if alloc == nil || base != nil && !types.Identical(base, alloc.Type()) {
			return false
		}
		base = alloc.Type()
	}
	return true
}

func returns(fn *ssa.Function) []*ssa.Return {
	var out []*ssa.Return
	for _, block := range fn.Blocks {
		if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok {
			out = append(out, ret)
		}
	}
	return out
}

// returnsInterior: хоч один return віддає &x.f чи x[i:j].
func returnsInterior(fn *ssa.Function) bool {
	for _, ret := range returns(fn) {
		if len(ret.Results) == 1 && interiorBase(ret.Results[0]) != nil {
			return true
		}
	}
	return false
}

// InteriorBase повертає тип об'єкта, на який вказує свіжий внутрішній
// результат виклику call, або nil, якщо результат не внутрішній чи тіла
// викликаної функції немає. Слово цього об'єкта знаходить runtime.Base.
func InteriorBase(call *ssa.Call) types.Type {
	callee := compiled(call.Call.StaticCallee())
	if callee == nil || callee.Blocks == nil || !returnsInterior(callee) {
		return nil
	}
	for _, ret := range returns(callee) {
		if alloc := interiorBase(ret.Results[0]); alloc != nil {
			return pointee(alloc.Type())
		}
	}
	return nil
}

// FreshIfaceBase повертає тип об'єкта, на який вказує слово даних свіжого
// результату-інтерфейсу виклику call (P12.5.5.5), або nil, якщо результат не
// інтерфейс чи тіла викликаної функції немає.
func FreshIfaceBase(call *ssa.Call) types.Type {
	sig := call.Call.Signature()
	index := FreshIndex(sig)
	if index < 0 || !types.IsInterface(sig.Results().At(index).Type()) {
		return nil
	}
	if t := freshDynamic(call, map[*ssa.Function]bool{}); t != nil {
		return pointee(t)
	}
	return nil
}

// ifaceDynamic повертає єдиний динамічний тип-вказівник результату-інтерфейсу
// fn у позиції FreshIndex або nil, якщо типів кілька чи якийсь невідомий.
// Значення йдуть через phi, комірку результату і свіжі виклики.
func ifaceDynamic(fn *ssa.Function, visiting map[*ssa.Function]bool) types.Type {
	if visiting[fn] {
		return nil
	}
	visiting[fn] = true
	defer delete(visiting, fn)
	var found types.Type
	known := true
	seen := map[ssa.Value]bool{}
	var walk func(ssa.Value)
	walk = func(v ssa.Value) {
		if !known || seen[v] {
			return
		}
		seen[v] = true
		var t types.Type
		switch v := v.(type) {
		case *ssa.Const:
			if !v.IsNil() {
				known = false
			}
			return
		case *ssa.Phi:
			for _, edge := range v.Edges {
				walk(edge)
			}
			return
		case *ssa.UnOp:
			cells := map[ssa.Value]bool{}
			if v.Op != token.MUL || !cellAliases(v.X, cells) {
				known = false
				return
			}
			for cell := range cells {
				for _, ref := range *cell.Referrers() {
					if store, ok := ref.(*ssa.Store); ok {
						walk(store.Val)
					}
				}
			}
			return
		case *ssa.MakeInterface:
			t = v.X.Type()
		case *ssa.Call:
			t = freshDynamic(v, visiting)
		case *ssa.Extract:
			if call, ok := v.Tuple.(*ssa.Call); ok && v.Index == FreshIndex(call.Call.Signature()) {
				t = freshDynamic(call, visiting)
			}
		}
		switch {
		case t == nil || pointee(t) == nil:
			known = false
		case found == nil:
			found = t
		case !types.Identical(found, t):
			known = false
		}
	}
	index := FreshIndex(fn.Signature)
	for _, ret := range returns(fn) {
		walk(ret.Results[index])
	}
	if !known {
		return nil
	}
	return found
}

// freshDynamic — динамічний тип результату виклику: статичний тип
// вказівника або тип, який повертає тіло викликаної функції-інтерфейсу.
// Для методу інтерфейсу тип у всіх реалізацій один (P12.5.5.6).
func freshDynamic(call *ssa.Call, visiting map[*ssa.Function]bool) types.Type {
	callees, ok := freshCallees(call)
	if !ok {
		return nil
	}
	var found types.Type
	for _, callee := range callees {
		t := calleeDynamic(callee, visiting)
		if t == nil || found != nil && !types.Identical(found, t) {
			return nil
		}
		found = t
	}
	return found
}

func calleeDynamic(callee *ssa.Function, visiting map[*ssa.Function]bool) types.Type {
	if callee.Blocks == nil {
		return nil
	}
	index := FreshIndex(callee.Signature)
	if index < 0 {
		return nil
	}
	t := callee.Signature.Results().At(index).Type()
	if !types.IsInterface(t) {
		return t
	}
	return ifaceDynamic(callee, visiting)
}

// freshCallees повертає тіла, які може виконати call: статично викликану
// функцію або реалізації методу інтерфейсу (invokeTargets).
func freshCallees(call *ssa.Call) ([]*ssa.Function, bool) {
	if call.Call.IsInvoke() {
		return invokeTargets(call)
	}
	callee := compiled(call.Call.StaticCallee())
	return []*ssa.Function{callee}, callee != nil
}

// invokeTargets повертає тіла реалізацій методу виклику через інтерфейс
// (P12.5.5.6): методи з тим самим ключем і сигнатурою в усіх типах програми,
// яку опублікував PublishProgram. Тип, що має такий метод, але не весь
// інтерфейс, лише звужує правило. false — програма інша, реалізацій немає
// або тіла якоїсь не видно.
func invokeTargets(call *ssa.Call) ([]*ssa.Function, bool) {
	programMu.Lock()
	published := declaredIn != nil && declaredIn == call.Parent().Prog
	impls := implBy[methodKey(call.Call.Method)]
	programMu.Unlock()
	if !published {
		return nil, false
	}
	sig := call.Call.Signature()
	var out []*ssa.Function
	for _, m := range impls {
		if !types.Identical(m.sig, sig) {
			continue
		}
		if m.fn == nil {
			return nil, false
		}
		if fn := compiled(m.fn); !slices.Contains(out, fn) {
			out = append(out, fn)
		}
	}
	return out, len(out) > 0
}

// interiorBase повертає Alloc в основі ланцюга FieldAddr і Slice з хоча б
// одного кроку, або nil.
func interiorBase(v ssa.Value) *ssa.Alloc {
	steps := 0
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.Alloc:
			if steps == 0 {
				return nil
			}
			return x
		default:
			return nil
		}
		steps++
	}
}

// ownedInterior повертає купový Alloc x, якщо v — &x.f чи x[i:j] всередині
// x, а x і похідні від нього лише повертаються, читаються, пишуться і
// порівнюються. Поле обходу не повертається і не читається, як в owner.uses.
func ownedInterior(v ssa.Value, fresh map[*ssa.Function]bool) *ssa.Alloc {
	alloc := interiorBase(v)
	if alloc == nil || !alloc.Heap || !insideBlock(v) || !derivedUses(alloc, alloc, fresh) {
		return nil
	}
	return alloc
}

// insideBlock: вказівник ланцюга лежить усередині блока, а не на його кінці,
// де runtime.Base знайшов би наступний блок. Поле нульового розміру і зріз
// з невідомим чи крайнім low відкидаються.
func insideBlock(v ssa.Value) bool {
	low := int64(0)
	for {
		switch x := v.(type) {
		case *ssa.FieldAddr:
			if sizes.Sizeof(pointee(x.Type())) == 0 {
				return false
			}
			low, v = 0, x.X
			continue
		case *ssa.Slice:
			if x.Low != nil {
				c, ok := x.Low.(*ssa.Const)
				if !ok {
					return false
				}
				low += c.Int64()
			}
			v = x.X
			if _, ok := v.(*ssa.Slice); ok {
				continue
			}
			arr, ok := pointee(v.Type()).Underlying().(*types.Array)
			if !ok || low >= arr.Len() {
				return false
			}
			low = 0
			continue
		}
		return true
	}
}

// sizes лише відрізняє нульовий розмір, а він від платформи не залежить.
var sizes = types.SizesFor("gc", "amd64")

// derivedUses: val — base чи похідний від нього вказівник, і кожне його
// вживання тримає об'єкт у функції або повертає похідний вказівник.
func derivedUses(val ssa.Value, base *ssa.Alloc, fresh map[*ssa.Function]bool) bool {
	refs := val.Referrers()
	if refs == nil {
		return true
	}
	for _, ref := range *refs {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.Return:
			if val == base {
				return false
			}
		case *ssa.BinOp:
			if ref.Op != token.EQL && ref.Op != token.NEQ {
				return false
			}
		case *ssa.UnOp:
			if ref.Op != token.MUL {
				return false
			}
		case *ssa.Store:
			if ref.Addr != val {
				return false
			}
			// Запис цілого об'єкта копіює й поля обходу, тож лише константа.
			if _, ok := ref.Val.(*ssa.Const); val == base && !ok {
				return false
			}
		case *ssa.FieldAddr:
			if ringField(ref) {
				if !ownedField(ref, true, fresh) {
					return false
				}
				continue
			}
			if !derivedUses(ref, base, fresh) {
				return false
			}
		case *ssa.IndexAddr:
			if !derivedUses(ref, base, fresh) {
				return false
			}
		case *ssa.Slice:
			if !derivedUses(ref, base, fresh) {
				return false
			}
		case *ssa.Call:
			name, ok := builtinName(&ref.Call)
			if !ok || name != "len" && name != "cap" && name != "copy" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// freshAllocs повертає купові Alloc, які свіжа функція повертає.
func freshAllocs(fn *ssa.Function) []*ssa.Alloc {
	var out []*ssa.Alloc
	seen := map[ssa.Value]bool{}
	var walk func(ssa.Value)
	walk = func(v ssa.Value) {
		if seen[v] {
			return
		}
		seen[v] = true
		switch v := v.(type) {
		case *ssa.Phi:
			for _, edge := range v.Edges {
				walk(edge)
			}
		case *ssa.Alloc:
			out = append(out, v)
		case *ssa.MakeInterface:
			walk(v.X)
		case *ssa.UnOp:
			// Комірка результату: замикання пишуть у неї лише nil і її ж
			// значення, тож об'єкти — ті, що пише сама функція.
			if cell, ok := v.X.(*ssa.Alloc); ok {
				for _, ref := range *cell.Referrers() {
					if store, ok := ref.(*ssa.Store); ok && store.Addr == cell {
						walk(store.Val)
					}
				}
			}
		case *ssa.FieldAddr, *ssa.Slice:
			if alloc := interiorBase(v); alloc != nil {
				out = append(out, alloc)
			}
		}
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if ret, ok := instr.(*ssa.Return); ok {
				walk(ret.Results[FreshIndex(fn.Signature)])
			}
		}
	}
	return out
}

// freshCall: кожне тіло, яке може виконати call, має свіжий результат.
func freshCall(call *ssa.Call, fresh map[*ssa.Function]bool) bool {
	callees, ok := freshCallees(call)
	if !ok {
		return false
	}
	for _, callee := range callees {
		if !freshCallee(callee, fresh) {
			return false
		}
	}
	return true
}

func freshCallee(callee *ssa.Function, fresh map[*ssa.Function]bool) bool {
	// Внутрішній результат — не початок об'єкта: ні повернути його як свій,
	// ні перемістити в поле обходу не можна.
	if callee.Blocks != nil && returnsInterior(callee) {
		return false
	}
	if fresh[callee] {
		return true
	}
	// Функція поза цим набором свіжа лише за публікацією тієї ж програми.
	programMu.Lock()
	defer programMu.Unlock()
	return freshProg == callee.Prog && freshBy[callee]
}

// owner перевіряє, що результат у позиції index — власний об'єкт функції.
type owner struct {
	index  int
	fresh  map[*ssa.Function]bool
	lookup func(*ssa.Function) *Summary
	// dynamic — тип-вказівник об'єкта; через нього виклик методу
	// інтерфейсу знаходить метод (P12.5.5.5).
	dynamic types.Type
	// cell — комірка результату і її вільні змінні в defer-замиканнях
	// (P12.5.5.4); nil, доки return не прочитав комірку.
	cell map[ssa.Value]bool
}

// result: v — власний купový Alloc, свіжий результат іншого виклику,
// значення комірки результату або phi таких значень, і нічого, крім
// повернення в позиції index і власних полів, його не бачить.
func (o *owner) result(v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	switch v := v.(type) {
	case *ssa.Phi:
		for _, edge := range v.Edges {
			if !o.result(edge, seen) {
				return false
			}
		}
		return true
	case *ssa.Const:
		// return nil, err: викликач зменшує nil, а DecAccounted його пропускає.
		return v.IsNil()
	case *ssa.Alloc:
		return v.Heap && o.uses(v, map[ssa.Value]bool{})
	case *ssa.Call:
		return freshCall(v, o.fresh) && o.uses(v, map[ssa.Value]bool{})
	case *ssa.Extract:
		call, ok := v.Tuple.(*ssa.Call)
		return ok && v.Index == FreshIndex(call.Call.Signature()) && freshCall(call, o.fresh) &&
			o.uses(v, map[ssa.Value]bool{})
	case *ssa.UnOp:
		return v.Op == token.MUL && o.ownedCell(v.X)
	case *ssa.MakeInterface:
		// Об'єкт у слові даних; uses(X) перевіряє і сам інтерфейс.
		return o.result(v.X, seen)
	default:
		return false
	}
}

// ownedCell: x — комірка іменованого результату (newRows драйвера sqlite):
// функція пише в неї власні результати, замикання — лише nil, її ж значення
// і свіжі результати викликів (stmt.query, P12.5.5.5), а прочитане з неї
// вживається, як в uses. Комірка в результаті одна; її значення — як ребра phi.
func (o *owner) ownedCell(x ssa.Value) bool {
	cell, ok := x.(*ssa.Alloc)
	if !ok {
		return false
	}
	if o.cell != nil {
		return o.cell[cell]
	}
	o.cell = map[ssa.Value]bool{}
	if !cellAliases(cell, o.cell) {
		return false
	}
	for alias := range o.cell {
		for _, ref := range *alias.Referrers() {
			switch ref := ref.(type) {
			case *ssa.Store:
				if c, ok := ref.Val.(*ssa.Const); ok && c.IsNil() {
					continue
				}
				if load, ok := ref.Val.(*ssa.UnOp); ok && load.Op == token.MUL && o.cell[load.X] {
					continue
				}
				if alias != cell && !calledResult(ref.Val) || !o.result(ref.Val, map[ssa.Value]bool{}) {
					return false
				}
			case *ssa.UnOp:
				if !o.uses(ref, map[ssa.Value]bool{}) {
					return false
				}
			}
		}
	}
	return true
}

// calledResult: v — результат виклику чи інтерфейс з ним. Замикання не
// пише в комірку власний Alloc: AllocCounted рахується лише для функції.
func calledResult(v ssa.Value) bool {
	if mi, ok := v.(*ssa.MakeInterface); ok {
		v = mi.X
	}
	switch v.(type) {
	case *ssa.Call, *ssa.Extract:
		return true
	}
	return false
}

// cellAliases додає в out комірку і вільні змінні замикань, які її
// захоплюють. Комірку лише читають і пишуть; замикання відкладають через
// defer або кличуть одразу: обидва виконуються в кадрі, а горутина пережила б
// його.
func cellAliases(cell ssa.Value, out map[ssa.Value]bool) bool {
	out[cell] = true
	for _, ref := range *cell.Referrers() {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.Store:
			if ref.Addr != cell {
				return false
			}
		case *ssa.UnOp:
			if ref.Op != token.MUL {
				return false
			}
		case *ssa.MakeClosure:
			for _, use := range *ref.Referrers() {
				switch use := use.(type) {
				case *ssa.DebugRef:
				case *ssa.Defer:
					if use.Call.Value != ref || slices.Contains(use.Call.Args, ssa.Value(ref)) {
						return false
					}
				case *ssa.Call:
					if use.Call.Value != ref || slices.Contains(use.Call.Args, ssa.Value(ref)) {
						return false
					}
				default:
					return false
				}
			}
			fn := ref.Fn.(*ssa.Function)
			for i, bound := range ref.Bindings {
				if bound == cell && !cellAliases(fn.FreeVars[i], out) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// uses: v повертають у позиції index, порівнюють, кладуть у phi чи комірку
// результату, що далі так само, пишуть і читають його поля або позичають
// виклику. У поле обходу йде nil чи свіжий результат, який більше ніде не
// вживається; поле обходу не читається, бо інакше дитина, яку звільнить
// власник, вийшла б назовні.
func (o *owner) uses(v ssa.Value, seen map[ssa.Value]bool) bool {
	if seen[v] {
		return true
	}
	seen[v] = true
	refs := v.Referrers()
	if refs == nil {
		return true
	}
	ring := CyclicFields(pointee(v.Type()))
	for _, ref := range *refs {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.Return:
			// Той самий об'єкт в іншій позиції результату — друга втеча.
			for i, res := range ref.Results {
				if res == v && i != o.index {
					return false
				}
			}
		case *ssa.Phi:
			if !o.uses(ref, seen) {
				return false
			}
		case *ssa.BinOp:
			if ref.Op != token.EQL && ref.Op != token.NEQ {
				return false
			}
		case *ssa.Store:
			if ref.Addr != v {
				// Значення комірки перевіряє ownedCell.
				if ref.Val == v && o.cell[ref.Addr] {
					continue
				}
				return false
			}
			if _, ok := ref.Val.(*ssa.Const); !ok {
				return false
			}
		case *ssa.FieldAddr:
			if !ownedField(ref, slices.Contains(ring, ref.Field), o.fresh) {
				return false
			}
		case *ssa.MakeInterface:
			if !o.uses(ref, seen) {
				return false
			}
		case *ssa.TypeAssert:
			if !o.asserted(ref, seen) {
				return false
			}
		case *ssa.Call:
			if !o.borrowed(ref, v) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// asserted: r.(*rows) з власного інтерфейсу — той самий об'єкт.
func (o *owner) asserted(assert *ssa.TypeAssert, seen map[ssa.Value]bool) bool {
	if !assert.CommaOk {
		return o.uses(assert, seen)
	}
	for _, ref := range *assert.Referrers() {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.Extract:
			if ref.Index == 0 && !o.uses(ref, seen) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// borrowed: виклик лише позичає v (r.Close() у newRows): за зведенням
// параметр не зберігається, не повертається і не закріплюється. З полями
// обходу і вміст параметра не виходить, бо дитину звільнить власник. Метод
// інтерфейсу на v (P12.5.5.5) — метод динамічного типу, v — його отримувач.
func (o *owner) borrowed(call *ssa.Call, v ssa.Value) bool {
	if o.lookup == nil {
		return false
	}
	callee, params := call.Call.StaticCallee(), call.Call.Args
	if call.Call.IsInvoke() {
		if o.dynamic == nil {
			return false
		}
		prog := call.Parent().Prog
		if prog.MethodSets.MethodSet(o.dynamic).Lookup(call.Call.Method.Pkg(), call.Call.Method.Name()) == nil {
			return false
		}
		callee = prog.LookupMethod(o.dynamic, call.Call.Method.Pkg(), call.Call.Method.Name())
		params = append([]ssa.Value{call.Call.Value}, params...)
	} else if call.Call.Value == v {
		return false
	}
	if callee == nil {
		return false
	}
	sum := o.lookup(callee)
	if sum == nil {
		return false
	}
	ring := len(CyclicFields(pointee(v.Type()))) > 0
	if o.dynamic != nil && types.IsInterface(v.Type()) {
		ring = len(CyclicFields(pointee(o.dynamic))) > 0
	}
	for i, arg := range params {
		if arg != v {
			continue
		}
		if i >= len(sum.Params) {
			return false
		}
		p := sum.Params[i]
		if p.Unknown || p.Side != 0 || len(p.Alias) > 0 || len(p.Holds) > 0 || p.Pinned || ring && p.Content != 0 {
			return false
		}
	}
	return true
}

func ownedField(addr *ssa.FieldAddr, ring bool, fresh map[*ssa.Function]bool) bool {
	refs := addr.Referrers()
	if refs == nil {
		return true
	}
	for _, ref := range *refs {
		switch ref := ref.(type) {
		case *ssa.DebugRef:
		case *ssa.UnOp:
			if ring || ref.Op != token.MUL {
				return false
			}
		case *ssa.Store:
			if ref.Addr != addr {
				return false
			}
			if ring && !movedChild(ref.Val, ref, fresh) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// movedChild: nil або свіжий результат виклику, єдине вживання якого — цей запис.
func movedChild(v ssa.Value, store *ssa.Store, fresh map[*ssa.Function]bool) bool {
	if c, ok := v.(*ssa.Const); ok {
		return c.IsNil()
	}
	call, ok := v.(*ssa.Call)
	// Каскад через поле-інтерфейс — P12.5.5.10.
	if !ok || types.IsInterface(call.Type()) || !freshCall(call, fresh) {
		return false
	}
	refs := call.Referrers()
	if refs == nil {
		return false
	}
	// DebugRef з ssa.GlobalDebug значення не тримає.
	for _, ref := range *refs {
		if _, debug := ref.(*ssa.DebugRef); !debug && ref != store {
			return false
		}
	}
	return true
}

// freshSites повертає виклики зі свіжим результатом: статичні — за зведенням
// v1, методу інтерфейсу — за свіжістю опублікованої програми. Без v1 (v0,
// корпус) таких місць немає.
func (v1 *v1Ctx) freshSites(instrs []ssa.Instruction) map[ssa.Instruction]bool {
	if v1 == nil {
		return nil
	}
	var out map[ssa.Instruction]bool
	for _, instr := range instrs {
		call, ok := instr.(*ssa.Call)
		if !ok {
			continue
		}
		if call.Call.IsInvoke() {
			if !freshCall(call, nil) {
				continue
			}
		} else if callee := call.Call.StaticCallee(); callee == nil {
			continue
		} else if sum := summaryOf(v1, callee); sum == nil || !sum.Fresh || sum.Interior && InteriorBase(call) == nil {
			continue
		}
		site := freshValue(call)
		if site == nil {
			// Результат серед кількох відкинуто: об'єкт лишається живим.
			continue
		}
		if out == nil {
			out = map[ssa.Instruction]bool{}
		}
		out[site] = true
	}
	return out
}

// freshValue повертає значення свіжого результату виклику: сам виклик з
// одним результатом або Extract позиції FreshIndex. nil — Extract немає.
func freshValue(call *ssa.Call) ssa.Instruction {
	sig := call.Call.Signature()
	if sig.Results().Len() == 1 {
		return call
	}
	index := FreshIndex(sig)
	for _, ref := range *call.Referrers() {
		if ext, ok := ref.(*ssa.Extract); ok && ext.Index == index {
			return ext
		}
	}
	return nil
}

// siteCall повертає виклик місця: сам виклик чи кортеж Extract.
func siteCall(site ssa.Instruction) *ssa.Call {
	if ext, ok := site.(*ssa.Extract); ok {
		site, _ = ext.Tuple.(*ssa.Call)
	}
	call, _ := site.(*ssa.Call)
	return call
}

// freshSite: місце — свіжий виклик, а не append, чи Extract свіжого
// результату серед кількох. Слово дав викликаний код, тож таке місце
// звільняє лише Dec.
func freshSite(site ssa.Instruction) bool {
	if ext, ok := site.(*ssa.Extract); ok {
		_, call := ext.Tuple.(*ssa.Call)
		return call
	}
	call, ok := site.(*ssa.Call)
	return ok && ImplicitOrigin(call) == ""
}
