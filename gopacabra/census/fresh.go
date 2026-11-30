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
// -1 — такої позиції немає.
func FreshIndex(sig *types.Signature) int {
	results := sig.Results()
	if results.Len() == 1 {
		_, slice := results.At(0).Type().Underlying().(*types.Slice)
		if slice || pointee(results.At(0).Type()) != nil {
			return 0
		}
		return -1
	}
	index := -1
	for i := range results.Len() {
		if pointee(results.At(i).Type()) == nil {
			continue
		}
		if index >= 0 {
			return -1
		}
		index = i
	}
	return index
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

func freshCall(call *ssa.Call, fresh map[*ssa.Function]bool) bool {
	callee := compiled(call.Call.StaticCallee())
	// Внутрішній результат — не початок об'єкта: ні повернути його як свій,
	// ні перемістити в поле обходу не можна.
	if callee == nil || callee.Blocks != nil && returnsInterior(callee) {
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
	default:
		return false
	}
}

// ownedCell: x — комірка іменованого результату (newRows драйвера sqlite):
// функція пише в неї власні результати, defer-замикання — лише nil і її ж
// значення, а прочитане з неї вживається, як в uses. Комірка в результаті
// одна; її значення — як ребра phi.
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
				if alias != cell || !o.result(ref.Val, map[ssa.Value]bool{}) {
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

// cellAliases додає в out комірку і вільні змінні замикань, які її
// захоплюють. Комірку лише читають і пишуть; замикання лише відкладають
// через defer: горутина пережила б кадр, а виклик замикання тут не
// розбирається.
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
		case *ssa.Call:
			if !o.borrowed(ref, v, len(ring) > 0) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// borrowed: статичний виклик лише позичає v (r.Close() у newRows): за
// зведенням параметр не зберігається, не повертається і не закріплюється.
// З полями обходу і вміст параметра не виходить, бо дитину звільнить власник.
func (o *owner) borrowed(call *ssa.Call, v ssa.Value, ring bool) bool {
	callee := call.Call.StaticCallee()
	if callee == nil || call.Call.Value == v || o.lookup == nil {
		return false
	}
	sum := o.lookup(callee)
	if sum == nil {
		return false
	}
	for i, arg := range call.Call.Args {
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
	if !ok || !freshCall(call, fresh) {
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

// freshSites повертає статичні виклики зі свіжим результатом за зведенням
// v1. Без v1 (v0, корпус) таких місць немає.
func (v1 *v1Ctx) freshSites(instrs []ssa.Instruction) map[ssa.Instruction]bool {
	if v1 == nil {
		return nil
	}
	var out map[ssa.Instruction]bool
	for _, instr := range instrs {
		call, ok := instr.(*ssa.Call)
		if !ok || call.Call.StaticCallee() == nil {
			continue
		}
		sum := summaryOf(v1, call.Call.StaticCallee())
		if sum == nil || !sum.Fresh || sum.Interior && InteriorBase(call) == nil {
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
