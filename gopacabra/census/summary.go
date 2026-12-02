package census

import (
	"go/token"
	"go/types"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// Summary — зведення параметрів однієї функції для класифікації v1.
// Індекс 0 — отримувач, якщо сигнатура його має. Факти йдуть між пакетами.
type Summary struct {
	Params []Param
	// Fresh — єдиний результат на кожному шляху return є новим куповим
	// об'єктом цієї функції чи свіжим результатом іншого виклику, без
	// жодної іншої втечі. Такий об'єкт виділяється AllocCounted, і одиниця
	// його слова переходить до викликача.
	Fresh bool
	// Interior — свіжий результат є &x.f чи x[i:j] власного купового Alloc x.
	// Слово лежить перед x, тож викликач знаходить його через runtime.Base.
	Interior bool
	// Builder — свіжий результат зібрано лише з власних Alloc цієї функції і
	// переміщених результатів будівників (P-NEW-05.1), без вказівників поза
	// полями обходу і без інших втеч. Таку структуру можна виділити в регіоні.
	Builder bool
}

// Param описує один параметр після міжпроцедурного розбору.
// Unknown означає невідомі цілі або відсутнє тіло: це ніколи не позичання.
// Side — код escapeKind для втечі самого вказівника; 0 означає, що параметр його не зберігає.
// Content — те саме для вказівника, зчитаного зсередини параметра.
// Alias — індекси результатів, у які вказівник протікає.
// Holds — індекси результатів, у пам'яті яких вказівник лежить (strings.Fields
// кладе підрядки параметра у свіжий зріз): прочитане з результату тримає
// аргумент.
// Writes — функція пише в пам'ять, досяжну з параметра, або передає його
// виклику, що пише.
// Pinned — сам вказівник параметра стає unsafe.Pointer тут чи у виклику:
// після цього хто тримає адресу, не видно, тож місце аргументу закріплене.
type Param struct {
	Unknown bool
	Side    uint8
	Content uint8
	Alias   []int
	Holds   []int
	Writes  bool
	Pinned  bool
}

// AFact позначає Summary фактом go/analysis.
func (*Summary) AFact() {}

// v1Ctx — зведення пакета і факти імпорту для одного проходу аналізатора.
type v1Ctx struct {
	sums     map[*ssa.Function]*Summary
	pass     *analysis.Pass
	pts      map[ssa.Value]siteSet
	contents map[ssa.Instruction]siteSet
	seen     map[*ssa.Function]resolved
	// inc — спільна передача у функцію з відомим зведенням.
	inc map[ssa.Instruction][]ssa.Value
	// noDec — невідомий виклик, переміщення або внутрішній вказівник.
	noDec map[ssa.Instruction]bool
	// skipGo — go втечі не дає: позначка місця без його передачі горутині.
	skipGo bool
}

// resolved — замкнені конкретні типи й функції однієї SSA-функції.
// localFacts дорогий, тож пакет рахує його один раз на функцію.
type resolved struct {
	concrete map[ssa.Value][]types.Type
	fns      map[ssa.Value][]*ssa.Function
}

type pset map[int]struct{}

func packageSummaries(pass *analysis.Pass, funcs []*ssa.Function) map[*ssa.Function]*Summary {
	cur := make(map[*ssa.Function]*Summary, len(funcs))
	for _, fn := range funcs {
		if fn == nil || fn.Blocks == nil {
			cur[fn] = unknownSummary(fn)
			continue
		}
		cur[fn] = &Summary{Params: make([]Param, len(fn.Params))}
	}
	cache := map[*ssa.Function]resolved{}
	callers := map[*ssa.Function][]*ssa.Function{}
	for _, fn := range funcs {
		if fn == nil || fn.Blocks == nil {
			continue
		}
		for _, cal := range calledFns(fn, cache) {
			callers[cal] = append(callers[cal], fn)
		}
	}
	lookup := func(fn *ssa.Function) *Summary {
		if s, ok := cur[fn]; ok {
			return s
		}
		if pass == nil {
			return unknownSummary(fn)
		}
		return importSummary(pass, fn)
	}
	queue := make([]*ssa.Function, 0, len(funcs))
	queued := map[*ssa.Function]bool{}
	push := func(fn *ssa.Function) {
		if fn == nil || fn.Blocks == nil || queued[fn] {
			return
		}
		queued[fn] = true
		queue = append(queue, fn)
	}
	for _, fn := range funcs {
		push(fn)
	}
	limit := len(funcs)*len(funcs) + 8
	steps := 0
	for head := 0; head < len(queue); head++ {
		fn := queue[head]
		queued[fn] = false
		steps++
		if steps > limit {
			for _, item := range funcs {
				cur[item] = unknownSummary(item)
			}
			break
		}
		next := summarize(fn, lookup, cache)
		if paramsEqual(cur[fn].Params, next.Params) {
			continue
		}
		cur[fn] = next
		for _, caller := range callers[fn] {
			push(caller)
		}
	}
	fresh := freshResults(funcs, lookup)
	for fn := range fresh {
		if s := cur[fn]; s != nil {
			s.Fresh = true
			s.Interior = returnsInterior(fn)
		}
	}
	for fn := range builderResults(funcs, fresh) {
		if s := cur[fn]; s != nil {
			s.Builder = true
		}
	}
	for _, fn := range funcs {
		if fn == nil || fn.Object() == nil || cur[fn] == nil {
			continue
		}
		obj := fn.Object()
		if pass == nil || !obj.Exported() {
			continue
		}
		publishSummary(obj, cur[fn])
		pass.ExportObjectFact(obj, cur[fn])
	}
	return cur
}

// summaryBy тримає зведення експортованих функцій між окремими проходами
// аналізатора. phase0 класифікує пакети модуля по одному: FactTypes на весь
// граф імпорту будує SSA залежностей і не вміщається в пам'ять.
var (
	summaryMu sync.Mutex
	summaryBy = map[string]*Summary{}
)

// ResetSummaries забуває зведення попереднього проходу phase0.
func ResetSummaries() {
	summaryMu.Lock()
	summaryBy = map[string]*Summary{}
	summaryMu.Unlock()
}

// programBy — зведення експортованих функцій, чиї тіла є в ssa.Program
// цієї збірки. Сховище аналізатора це не замінює.
var (
	programMu sync.Mutex
	programBy = map[string]*Summary{}
	overlayBy map[*ssa.Function]*ssa.Function
	// declaredIn — програма, для якої PublishProgram зібрав declaredMethods.
	declaredIn      *ssa.Program
	declaredMethods map[string]bool
	// implBy — методи типів declaredIn зі свіжою позицією результату за
	// ключем methodKey (P12.5.5.6).
	implBy map[string][]implMethod
)

// implMethod — метод типу програми, який може реалізувати метод інтерфейсу.
type implMethod struct {
	sig *types.Signature
	// fn — оголошене тіло; nil — тіла не видно (метод вбудованого
	// поля-інтерфейсу, метод узагальненого типу).
	fn *ssa.Function
}

// PublishProgram записує зведення експортованих функцій, чиї тіла вже є в prog.
// Виклик стоїть до пулу воркерів. FactTypes не вмикається. Функція без тіла запису не отримує.
// overlays — оверлеї збірки за шляхом пакета std (patch.Alt): функцію std,
// яку оверлей заміняє, census далі бачить тілом оверлея.
func PublishProgram(prog *ssa.Program, overlays map[string]*ssa.Package) {
	var funcs []*ssa.Function
	if prog != nil {
		for fn := range ssautil.AllFunctions(prog) {
			if fn == nil || fn.Blocks == nil {
				continue
			}
			funcs = append(funcs, fn)
		}
	}
	twins := overlayTwins(funcs, overlays)
	// Попередня публікація могла мати інші оверлеї: її свіжість і зведення
	// не мають просочитися в цей прогін.
	named := declaredTypes(prog, overlays)
	methods := methodNames(named)
	impls := implMethods(prog, named)
	programMu.Lock()
	overlayBy = twins
	declaredIn, declaredMethods, implBy = prog, methods, impls
	programBy = map[string]*Summary{}
	freshProg, freshBy, builderBy = nil, nil, nil
	programMu.Unlock()
	sums := packageSummaries(nil, funcs)
	fresh := map[*ssa.Function]bool{}
	builders := map[*ssa.Function]bool{}
	for fn, sum := range sums {
		if sum != nil && sum.Fresh {
			fresh[fn] = true
		}
		if sum != nil && sum.Builder {
			builders[fn] = true
		}
	}
	publishFresh(prog, fresh, builders)
	next := map[string]*Summary{}
	for _, fn := range funcs {
		sum := sums[fn]
		obj := fn.Object()
		if obj == nil || !obj.Exported() || sum == nil || !declared(fn) {
			continue
		}
		key := summaryKey(obj)
		if key == "" {
			continue
		}
		next[key] = sum
	}
	programMu.Lock()
	programBy = next
	programMu.Unlock()
}

// methodNames збирає ключі (methodKey) методів, оголошених на типах named.
// Метод інтерфейсу, якого тут немає, не має реалізації в програмі: тип,
// локальний у функції, методів не оголошує, а вбудоване поле лише просуває
// чужий оголошений метод.
func methodNames(named []*types.Named) map[string]bool {
	names := map[string]bool{}
	for _, t := range named {
		for m := range t.Methods() {
			names[methodKey(m)] = true
		}
	}
	return names
}

// implMethods збирає методи зі свіжою позицією результату з множин методів
// типів програми: типів, яких потребує рантайм (зокрема всіх, що стають
// інтерфейсом), і типів named та вказівників на них. Тіло — оголошений
// метод: обгортка отримувача чи вбудованого поля лише пересилає його результат.
func implMethods(prog *ssa.Program, named []*types.Named) map[string][]implMethod {
	if prog == nil {
		return nil
	}
	impls := map[string][]implMethod{}
	add := func(t types.Type) {
		mset := types.NewMethodSet(t)
		for sel := range mset.Methods() {
			obj := sel.Obj().(*types.Func)
			sig := sel.Type().(*types.Signature)
			if FreshIndex(sig) < 0 {
				continue
			}
			impls[methodKey(obj)] = append(impls[methodKey(obj)], implMethod{sig: sig, fn: declaredBody(prog, obj)})
		}
	}
	for _, t := range prog.RuntimeTypes() {
		add(t)
	}
	for _, t := range named {
		if !types.IsInterface(t) {
			add(t)
			add(types.NewPointer(t))
		}
	}
	return impls
}

// declaredBody — функція оголошеного методу obj або nil для методу
// інтерфейсу й методу узагальненого типу.
func declaredBody(prog *ssa.Program, obj *types.Func) *ssa.Function {
	recv := obj.Signature().Recv()
	if recv == nil || types.IsInterface(recv.Type()) || obj.Origin() != obj {
		return nil
	}
	base := recv.Type()
	if ptr, ok := base.(*types.Pointer); ok {
		base = ptr.Elem()
	}
	if named, ok := types.Unalias(base).(*types.Named); ok && (named.TypeParams().Len() > 0 || named.TypeArgs().Len() > 0) {
		return nil
	}
	return prog.FuncValue(obj)
}

// declaredTypes повертає іменовані типи рівня пакета з усіх пакетів prog,
// їхніх імпортів та оверлеїв.
func declaredTypes(prog *ssa.Program, overlays map[string]*ssa.Package) []*types.Named {
	if prog == nil {
		return nil
	}
	var out []*types.Named
	seen := map[*types.Package]bool{}
	var visit func(*types.Package)
	visit = func(pkg *types.Package) {
		if pkg == nil || seen[pkg] {
			return
		}
		seen[pkg] = true
		scope := pkg.Scope()
		for _, name := range scope.Names() {
			tn, ok := scope.Lookup(name).(*types.TypeName)
			if !ok || tn.IsAlias() {
				continue
			}
			if named, ok := tn.Type().(*types.Named); ok {
				out = append(out, named)
			}
		}
		for _, imp := range pkg.Imports() {
			visit(imp)
		}
	}
	for _, pkg := range prog.AllPackages() {
		visit(pkg.Pkg)
	}
	for _, alt := range overlays {
		visit(alt.Pkg)
	}
	return out
}

// methodKey — ім'я методу; неекспортоване ім'я — разом зі шляхом пакета.
func methodKey(m *types.Func) string {
	if m.Exported() || m.Pkg() == nil {
		return m.Name()
	}
	return m.Pkg().Path() + "." + m.Name()
}

// unimplemented звітує, що жоден тип prog не оголошує method: виклик його
// через інтерфейс недосяжний, бо значення такого інтерфейсу завжди nil.
func unimplemented(prog *ssa.Program, method *types.Func) bool {
	programMu.Lock()
	defer programMu.Unlock()
	return prog != nil && prog == declaredIn && !declaredMethods[methodKey(method)]
}

// overlayTwins зіставляє оголошені функції й методи std з однойменними в
// оверлеї: cl компілює тіло оверлея замість кожного такого імені. Двійник з
// іншою кількістю параметрів чи результатів не береться.
func overlayTwins(funcs []*ssa.Function, overlays map[string]*ssa.Package) map[*ssa.Function]*ssa.Function {
	twins := map[*ssa.Function]*ssa.Function{}
	for _, fn := range funcs {
		obj, ok := fn.Object().(*types.Func)
		if !ok || obj.Pkg() == nil || !declared(fn) {
			continue
		}
		alt := overlays[obj.Pkg().Path()]
		if alt == nil {
			continue
		}
		twin := overlayTwin(alt, obj)
		if twin == nil || twin.Blocks == nil || len(twin.Params) != len(fn.Params) ||
			twin.Signature.Results().Len() != fn.Signature.Results().Len() {
			continue
		}
		twins[fn] = twin
	}
	return twins
}

func overlayTwin(alt *ssa.Package, obj *types.Func) *ssa.Function {
	recv := obj.Signature().Recv()
	if recv == nil {
		return alt.Func(obj.Name())
	}
	base := recv.Type()
	if ptr, isPtr := base.(*types.Pointer); isPtr {
		base = ptr.Elem()
	}
	named, ok := types.Unalias(base).(*types.Named)
	if !ok {
		return nil
	}
	typ := alt.Type(named.Obj().Name())
	if typ == nil {
		return nil
	}
	altNamed, ok := typ.Type().(*types.Named)
	if !ok {
		return nil
	}
	for method := range altNamed.Methods() {
		if method.Name() == obj.Name() {
			return alt.Prog.FuncValue(method)
		}
	}
	return nil
}

// compiled повертає функцію, тіло якої збірка компілює замість fn: двійника
// з оверлея або саму fn.
func compiled(fn *ssa.Function) *ssa.Function {
	programMu.Lock()
	defer programMu.Unlock()
	if twin := overlayBy[fn]; twin != nil {
		return twin
	}
	return fn
}

func publishedSummary(fn *ssa.Function) *Summary {
	if fn == nil || fn.Blocks == nil || !declared(fn) {
		return nil
	}
	obj := fn.Object()
	if obj == nil || !obj.Exported() {
		return nil
	}
	key := summaryKey(obj)
	if key == "" {
		return nil
	}
	programMu.Lock()
	defer programMu.Unlock()
	return programBy[key]
}

func publishSummary(obj types.Object, sum *Summary) {
	key := summaryKey(obj)
	if key == "" || sum == nil {
		return
	}
	summaryMu.Lock()
	summaryBy[key] = sum
	summaryMu.Unlock()
}

func storedSummary(obj types.Object) *Summary {
	key := summaryKey(obj)
	if key == "" {
		return nil
	}
	summaryMu.Lock()
	defer summaryMu.Unlock()
	return summaryBy[key]
}

// declared звітує, що fn — сама оголошена функція свого types.Object.
// Обгортка (*T).M і екземпляр узагальненої функції мають той самий Object,
// але інші параметри: їхнє зведення під ключем об'єкта підмінило б оголошене.
func declared(fn *ssa.Function) bool {
	return fn.Synthetic == "" && fn.Origin() == nil
}

func summaryKey(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	return obj.Pkg().Path() + " " + types.ObjectString(obj, nil)
}

// summaryIndex — індекс Param для аргумента виклику.
// У invoke отримувач не входить у Args: він уже в слоті 0 зведення.
func summaryIndex(call *ssa.CallCommon, arg int) int {
	if call.IsInvoke() {
		return arg + 1
	}
	return arg
}

func importSummary(pass *analysis.Pass, fn *ssa.Function) *Summary {
	if fn != nil && fn.Object() != nil {
		var got Summary
		if pass != nil && pass.ImportObjectFact(fn.Object(), &got) {
			return &got
		}
		// pass == nil — виклик компілятора. Чуже зведення з попереднього
		// проходу не робить виклик відомим: невідоме лишається невідомим.
		if pass != nil {
			if stored := storedSummary(fn.Object()); stored != nil {
				return stored
			}
		}
	}
	return unknownSummary(fn)
}

func unknownSummary(fn *ssa.Function) *Summary {
	n := 0
	if fn != nil {
		n = len(fn.Params)
		if n == 0 && fn.Signature != nil {
			n = fn.Signature.Params().Len()
			if fn.Signature.Recv() != nil {
				n++
			}
		}
	}
	s := &Summary{Params: make([]Param, n)}
	if fn != nil && fn.Blocks == nil {
		if params, ok := runtimeSummaries[strings.TrimPrefix(fn.String(), overlayPrefix)]; ok && len(params) == n {
			copy(s.Params, params)
			return s
		}
	}
	borrow := fn != nil && fn.Blocks == nil && runtimeBorrow(fn.String())
	for i := range s.Params {
		if borrow && i == 0 {
			s.Params[i].Writes = true
			continue
		}
		s.Params[i].Unknown = true
	}
	return s
}

// escapeHint: fn — internal/abi.Escape, підказка escape-аналізу gc.
// Запис у глобальну змінну під alwaysFalse не виконується ніколи, тож
// вказівник іде лише в результат.
func escapeHint(fn *ssa.Function) bool {
	origin := fn.Origin()
	if origin == nil {
		origin = fn
	}
	if origin.Pkg == nil || origin.Name() != "Escape" || len(fn.Params) != 1 {
		return false
	}
	path := origin.Pkg.Pkg.Path()
	return path == "internal/abi" || strings.HasSuffix(path, "/internal/lib/internal/abi")
}

// runtimeBorrows — функції stdlib без тіла, які рантайм llgo реалізує через
// linkname і які перший параметр-вказівник лише позичають на час виклику.
// Семафор ключує свій стан адресою як uintptr. synctest.associate кладе
// вказівник у мапу лише ключем і лише всередині бульбашки synctest.
var runtimeBorrows = map[string]bool{
	"sync.runtime_Semacquire":               true,
	"sync.runtime_SemacquireWaitGroup":      true,
	"sync.runtime_SemacquireMutex":          true,
	"sync.runtime_SemacquireRWMutex":        true,
	"sync.runtime_SemacquireRWMutexR":       true,
	"sync.runtime_Semrelease":               true,
	"internal/sync.runtime_SemacquireMutex": true,
	"internal/sync.runtime_Semrelease":      true,
	"internal/synctest.associate":           true,
	"internal/synctest.disassociate":        true,
	"internal/synctest.isAssociated":        true,
}

// overlayPrefix — шлях оверлеїв stdlib llgo (patch.Alt): функцію оверлея
// runtimeSummaries називає шляхом пакета stdlib.
const overlayPrefix = "github.com/xgo-dev/llgo/runtime/internal/lib/"

// runtimeSummaries — зведення функцій оверлеїв без тіла, які рантайм llgo
// реалізує через linkname. typedmemmove(t, dst, src) копіює *src у *dst:
// вміст src живе в dst після виклику. typedmemclr(t, ptr) лише обнуляє
// *ptr. ifaceE2I(t, src, dst) кладе src у *dst. Дескриптор типу t лише
// читається.
var runtimeSummaries = map[string][]Param{
	"reflect.typedmemmove": {{}, {Writes: true}, {Content: uint8(escapeCall)}},
	"reflect.typedmemclr":  {{}, {Writes: true}},
	"reflect.ifaceE2I":     {{}, {Side: uint8(escapeCall)}, {Writes: true}},
}

// typeDescriptor: t — *abi.Type рантайму llgo (і його аліас internal/abi.Type).
// Дескриптор типу статичний або, якщо його збудувала рефлексія, лежить у
// центральній мапі до кінця програми (інваріант value.go Value.typ і
// internal/abi.TypeOf, через який gc ставить noescape). Тож дескриптор,
// прочитаний з пам'яті параметра, не тримає ані параметр, ані його вміст.
// Адреса дескриптора, параметр і результат виклику цього правила не мають:
// рефлексія передає ними тип, який ще не потрапив у мапу.
func typeDescriptor(t types.Type) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Name() == "Type" && obj.Pkg() != nil && obj.Pkg().Path() == "github.com/xgo-dev/llgo/runtime/abi"
}

// runtimeBorrow: перший параметр функції name лише позичається — список
// runtimeBorrows або атомарна операція sync/atomic: її адресу llgo
// перетворює на інструкцію LLVM. Значення StorePointer і подібних
// лишається невідомим.
func runtimeBorrow(name string) bool {
	if runtimeBorrows[name] {
		return true
	}
	op, ok := strings.CutPrefix(name, "sync/atomic.")
	if !ok {
		return false
	}
	for _, prefix := range []string{"CompareAndSwap", "Add", "Load", "Store", "Swap", "And", "Or"} {
		typ, ok := strings.CutPrefix(op, prefix)
		if !ok {
			continue
		}
		switch typ {
		case "Int32", "Int64", "Uint32", "Uint64", "Uintptr", "Pointer":
			return true
		}
	}
	return false
}

func paramsEqual(a, b []Param) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Unknown != b[i].Unknown || a[i].Side != b[i].Side || a[i].Content != b[i].Content || a[i].Writes != b[i].Writes || a[i].Pinned != b[i].Pinned || !slices.Equal(a[i].Alias, b[i].Alias) || !slices.Equal(a[i].Holds, b[i].Holds) {
			return false
		}
	}
	return true
}

func calledFns(fn *ssa.Function, cache map[*ssa.Function]resolved) []*ssa.Function {
	instrs := instructions(fn)
	var dynamic []ssa.CallInstruction
	var out []*ssa.Function
	for _, instr := range instrs {
		call, ok := instr.(ssa.CallInstruction)
		if !ok {
			continue
		}
		common := call.Common()
		if _, builtin := builtinName(common); builtin {
			continue
		}
		if target := common.StaticCallee(); target != nil {
			out = append(out, compiled(target))
			continue
		}
		dynamic = append(dynamic, call)
	}
	if len(dynamic) == 0 {
		return out
	}
	got := remember(cache, fn)
	for _, call := range dynamic {
		targets, ok := callTargets(call.Common(), got.concrete, got.fns, fn.Prog)
		if !ok {
			continue
		}
		out = append(out, targets...)
	}
	return out
}

func dynamicCall(instrs []ssa.Instruction) bool {
	for _, instr := range instrs {
		call, ok := instr.(ssa.CallInstruction)
		if !ok {
			continue
		}
		common := call.Common()
		if _, builtin := builtinName(common); builtin {
			continue
		}
		if common.StaticCallee() == nil {
			return true
		}
	}
	return false
}

func remember(cache map[*ssa.Function]resolved, fn *ssa.Function) resolved {
	if fn == nil {
		return resolved{}
	}
	if got, ok := cache[fn]; ok {
		return got
	}
	concrete, fns := localFacts(instructions(fn))
	got := resolved{concrete: concrete, fns: fns}
	cache[fn] = got
	return got
}

func instructions(fn *ssa.Function) []ssa.Instruction {
	var instrs []ssa.Instruction
	for _, block := range fn.Blocks {
		instrs = append(instrs, block.Instrs...)
	}
	return instrs
}

func summarize(fn *ssa.Function, lookup func(*ssa.Function) *Summary, cache map[*ssa.Function]resolved) *Summary {
	sum := &Summary{Params: make([]Param, len(fn.Params))}
	if fn.Blocks == nil {
		return unknownSummary(fn)
	}
	if escapeHint(fn) {
		sum.Params[0].Alias = []int{0}
		return sum
	}
	instrs := instructions(fn)
	var concrete map[ssa.Value][]types.Type
	var knownFn map[ssa.Value][]*ssa.Function
	if dynamicCall(instrs) {
		got := remember(cache, fn)
		concrete, knownFn = got.concrete, got.fns
	}
	tok := map[ssa.Value]pset{}
	derived := map[ssa.Value]pset{}
	content := map[ssa.Value]pset{}
	tuple := map[*ssa.Call][]pset{}
	for i, param := range fn.Params {
		if containsRef(param.Type()) {
			tok[param] = pset{i: {}}
		}
	}
	cells := cellLoads(instrs)
	limit := len(instrs)*max(len(fn.Params), 1) + 2
	hit := true
	for range limit {
		changed := false
		for _, instr := range instrs {
			if applySummary(instr, sum, tok, derived, content, tuple, cells, lookup, concrete, knownFn, fn.Prog) {
				changed = true
			}
		}
		if !changed {
			hit = false
			break
		}
	}
	// Нерухомої точки немає: оптимістичне позичання було б хибним.
	if hit {
		return unknownSummary(fn)
	}
	return sum
}

func applySummary(instr ssa.Instruction, sum *Summary, tok, derived, content map[ssa.Value]pset, tuple map[*ssa.Call][]pset, cells map[*ssa.UnOp][]ssa.Value, lookup func(*ssa.Function) *Summary, concrete map[ssa.Value][]types.Type, knownFn map[ssa.Value][]*ssa.Function, prog *ssa.Program) bool {
	switch instr := instr.(type) {
	case *ssa.Go:
		return sideCall(sum, instr.Common(), escapeGo, tok, derived, content)
	case *ssa.Call:
		return applyCall(instr, &instr.Call, sum, tok, derived, content, tuple, lookup, concrete, knownFn, prog)
	case *ssa.Defer:
		return applyCall(instr, &instr.Call, sum, tok, derived, content, tuple, lookup, concrete, knownFn, prog)
	case *ssa.Return:
		changed := false
		for i, res := range instr.Results {
			if !containsRef(res.Type()) {
				continue // результат без вказівників нічого не аліасить
			}
			changed = sum.addAlias(tok[res], i) || changed
			changed = sum.addAlias(derived[res], i) || changed
			changed = sum.addAlias(content[res], i) || changed
			changed = sum.addHolds(content[res], i) || changed
		}
		return changed
	case *ssa.Store:
		extra := mergeSets(mergeSets(tok[instr.Val], derived[instr.Val]), content[instr.Val])
		target := mergeSets(tok[instr.Addr], derived[instr.Addr])
		changed := sum.markWrites(target)
		changed = storeInto(sum, target, instr.Val, tok, derived, content) || changed
		changed = unionAt(content, instr.Addr, extra) || changed
		if base := addressBase(instr.Addr); base != instr.Addr {
			changed = unionAt(content, base, extra) || changed
		}
		if fromGlobal(instr.Addr) {
			changed = sum.raiseSide(tok[instr.Val], escapeGlobal, false) || changed
			changed = sum.raiseSide(derived[instr.Val], escapeGlobal, true) || changed
			changed = sum.raiseSide(content[instr.Val], escapeGlobal, false) || changed
		}
		if _, captured := addressBase(instr.Addr).(*ssa.FreeVar); captured {
			// Захоплена змінна — комірка викликача: записане живе після виклику.
			changed = sum.raiseSide(tok[instr.Val], escapeCall, false) || changed
			changed = sum.raiseSide(derived[instr.Val], escapeCall, true) || changed
			changed = sum.raiseSide(content[instr.Val], escapeCall, false) || changed
		}
		return changed
	case *ssa.Send:
		return sendSide(sum, instr.X, tok, derived, content)
	case *ssa.Select:
		changed := false
		for _, st := range instr.States {
			if st.Dir == types.SendOnly {
				changed = sendSide(sum, st.Send, tok, derived, content) || changed
			}
		}
		return changed
	case *ssa.MapUpdate:
		extra := mergeSets(mergeSets(tok[instr.Value], derived[instr.Value]), mergeSets(tok[instr.Key], derived[instr.Key]))
		extra = mergeSets(extra, mergeSets(content[instr.Value], content[instr.Key]))
		target := mergeSets(tok[instr.Map], derived[instr.Map])
		changed := sum.markWrites(target)
		changed = storeInto(sum, target, instr.Value, tok, derived, content) || changed
		changed = storeInto(sum, target, instr.Key, tok, derived, content) || changed
		changed = unionAt(content, instr.Map, extra) || changed
		if base := addressBase(instr.Map); base != instr.Map {
			changed = unionAt(content, base, extra) || changed
		}
		if fromGlobal(instr.Map) {
			changed = sum.raiseSide(extra, escapeGlobal, false) || changed
		}
		return changed
	case *ssa.Panic:
		changed := sum.raiseSide(tok[instr.X], escapeCall, false)
		return sum.raiseSide(derived[instr.X], escapeCall, true) || changed
	case *ssa.UnOp:
		if instr.Op == token.MUL && typeDescriptor(instr.Type()) {
			return false
		}
		if instr.Op == token.MUL || instr.Op == token.ARROW {
			changed := unionAt(derived, instr, tok[instr.X])
			changed = unionAt(derived, instr, derived[instr.X]) || changed
			if stored, ok := cells[instr]; ok {
				// Прочитане з комірки — лише записане на шляху до читання.
				for _, v := range stored {
					for _, set := range []pset{tok[v], derived[v], content[v]} {
						changed = unionAt(tok, instr, set) || changed
						changed = unionAt(derived, instr, set) || changed
					}
				}
				return changed
			}
			// У локальній пам'яті лежать і самі параметри, і їхній вміст:
			// прочитане — обидва.
			changed = unionAt(tok, instr, content[instr.X]) || changed
			return unionAt(derived, instr, content[instr.X]) || changed
		}
		changed := unionAt(tok, instr, tok[instr.X])
		return unionAt(derived, instr, derived[instr.X]) || changed
	case *ssa.Convert:
		// Через unsafe.Pointer у пам'ять параметра можна записати що завгодно.
		changed := false
		if basic, ok := instr.Type().Underlying().(*types.Basic); ok && basic.Kind() == types.UnsafePointer {
			changed = sum.markWrites(mergeSets(tok[instr.X], derived[instr.X]))
			changed = sum.markPinned(tok[instr.X]) || changed
		}
		changed = unionAt(tok, instr, tok[instr.X]) || changed
		changed = unionAt(derived, instr, derived[instr.X]) || changed
		// (*T)(unsafe.Pointer(&x)) вказує в ту саму пам'ять, що й &x.
		return unionAt(content, instr, content[instr.X]) || changed
	case *ssa.Extract:
		call, ok := instr.Tuple.(*ssa.Call)
		if !ok {
			// Кортеж comma-ok (x.(T), m[k], <-ch) чи Next: елемент несе те
			// саме, що й кортеж.
			if !containsRef(instr.Type()) {
				return false
			}
			changed := unionAt(tok, instr, tok[instr.Tuple])
			changed = unionAt(derived, instr, derived[instr.Tuple]) || changed
			return unionAt(content, instr, content[instr.Tuple]) || changed
		}
		if instr.Index >= len(tuple[call]) {
			return false
		}
		return unionAt(tok, instr, tuple[call][instr.Index])
	case *ssa.MakeClosure:
		// Захоплена змінна лежить у комірці-binding: вміст комірки — вміст
		// замикання, тож go чи збереження замикання доходить до параметра.
		t, d := operandSets(instr, tok, derived)
		changed := unionAt(tok, instr, t)
		changed = unionAt(derived, instr, d) || changed
		for _, binding := range instr.Bindings {
			changed = unionAt(content, instr, content[binding]) || changed
		}
		return changed
	default:
		value, ok := instr.(ssa.Value)
		if !ok {
			return false
		}
		if field, ok := instr.(*ssa.Field); ok && typeDescriptor(field.Type()) {
			return false
		}
		t, d := operandSets(instr, tok, derived)
		changed := unionAt(tok, value, t)
		changed = unionAt(derived, value, d) || changed
		// Slice, FieldAddr, ChangeType, Phi вказують у ту саму пам'ять.
		_, c := operandSets(instr, nil, content)
		return unionAt(content, value, c) || changed
	}
}

// sendSide: x надіслано в канал — c <- x чи гілкою select.
func sendSide(sum *Summary, x ssa.Value, tok, derived, content map[ssa.Value]pset) bool {
	changed := sum.raiseSide(tok[x], escapeChannel, false)
	changed = sum.raiseSide(derived[x], escapeChannel, true) || changed
	return sum.raiseSide(content[x], escapeChannel, false) || changed
}

// storeInto: val записано в пам'ять параметрів target. Параметри, що лежать у
// val, ідуть з функції, крім самих target — їхній вміст лишається в них.
func storeInto(sum *Summary, target pset, val ssa.Value, tok, derived, content map[ssa.Value]pset) bool {
	if len(target) == 0 {
		return false
	}
	changed := sum.raiseSide(without(mergeSets(tok[val], content[val]), target), escapeCall, false)
	return sum.raiseSide(without(derived[val], target), escapeCall, true) || changed
}

func without(a, b pset) pset {
	out := pset{}
	for id := range a {
		if _, ok := b[id]; !ok {
			out[id] = struct{}{}
		}
	}
	return out
}

func applyCall(instr ssa.Instruction, call *ssa.CallCommon, sum *Summary, tok, derived, content map[ssa.Value]pset, tuple map[*ssa.Call][]pset, lookup func(*ssa.Function) *Summary, concrete map[ssa.Value][]types.Type, knownFn map[ssa.Value][]*ssa.Function, prog *ssa.Program) bool {
	if name, ok := builtinName(call); ok {
		if name == "append" && len(call.Args) > 0 {
			value, ok := instr.(ssa.Value)
			if !ok {
				return false
			}
			changed := unionAt(tok, value, tok[call.Args[0]])
			changed = unionAt(derived, value, derived[call.Args[0]]) || changed
			changed = unionAt(content, value, content[call.Args[0]]) || changed
			// Елементи другого аргументу лягають у масив результату. Без
			// вказівників (байти зрізу чи рядка) результат їх не тримає.
			if s, ok := value.Type().Underlying().(*types.Slice); len(call.Args) > 1 && (!ok || containsRef(s.Elem())) {
				elems := call.Args[1]
				changed = unionAt(content, value, mergeSets(mergeSets(tok[elems], derived[elems]), content[elems])) || changed
			}
			return changed
		}
		if aliasBuiltin(name) && len(call.Args) > 0 {
			// unsafe.String, unsafe.Slice, SliceData, StringData: та сама пам'ять.
			value, ok := instr.(ssa.Value)
			if !ok {
				return false
			}
			arg := call.Args[0]
			changed := unionAt(tok, value, tok[arg])
			changed = unionAt(derived, value, derived[arg]) || changed
			return unionAt(content, value, content[arg]) || changed
		}
		return false
	}
	if called, ok := fmtCalled(call); ok {
		// Результат fmt — нова пам'ять; аргументи, які fmt лише читає,
		// позичені.
		changed := false
		for _, arg := range called {
			changed = sum.markUnknown(tok[arg]) || changed
			changed = sum.markUnknown(derived[arg]) || changed
			changed = sum.markUnknown(content[arg]) || changed
		}
		return changed
	}
	targets, known := callTargets(call, concrete, knownFn, prog)
	nres := resultCount(call)
	if !known {
		return unknownArgs(sum, call, tok, derived, content)
	}
	changed := false
	flow := make([]pset, nres)
	for i, arg := range call.Args {
		ps, ok := mergedParam(targets, summaryIndex(call, i), lookup)
		if !ok || ps.Unknown {
			changed = sum.markUnknown(tok[arg]) || changed
			changed = sum.markUnknown(derived[arg]) || changed
			changed = sum.markUnknown(content[arg]) || changed
			continue
		}
		if ps.Writes {
			changed = sum.markWrites(mergeSets(tok[arg], derived[arg])) || changed
		}
		if ps.Pinned {
			changed = sum.markPinned(tok[arg]) || changed
		}
		changed = sum.raiseSide(tok[arg], escapeKind(ps.Side), false) || changed
		changed = sum.raiseSide(derived[arg], escapeKind(ps.Side), true) || changed
		changed = sum.raiseSide(tok[arg], escapeKind(ps.Content), true) || changed
		if ps.Side != 0 {
			changed = sum.raiseSide(content[arg], escapeKind(ps.Side), false) || changed
		}
		for _, ri := range ps.Alias {
			if ri < 0 || ri >= nres {
				continue
			}
			flow[ri] = mergeSets(flow[ri], tok[arg])
			flow[ri] = mergeSets(flow[ri], derived[arg])
			// Ціль повертає й прочитане з аргументу: параметр у полі локальної
			// структури (path.Clean → lazybuf.string) теж іде в результат.
			flow[ri] = mergeSets(flow[ri], content[arg])
		}
	}
	if value, ok := instr.(ssa.Value); ok && nres == 1 {
		changed = unionAt(tok, value, flow[0]) || changed
	}
	if callValue, ok := instr.(*ssa.Call); ok && nres > 1 {
		prev := tuple[callValue]
		if !flowsEqual(prev, flow) {
			tuple[callValue] = flow
			changed = true
		}
	}
	return changed
}

func sideCall(sum *Summary, call *ssa.CallCommon, k escapeKind, tok, derived, content map[ssa.Value]pset) bool {
	changed := false
	args := call.Args
	if call.Value != nil {
		// Значення функції чи отримувач invoke теж ідуть у горутину.
		args = append([]ssa.Value{call.Value}, args...)
	}
	for _, arg := range args {
		if arg == nil {
			continue
		}
		changed = sum.raiseSide(tok[arg], k, false) || changed
		changed = sum.raiseSide(derived[arg], k, true) || changed
		changed = sum.raiseSide(content[arg], k, false) || changed
	}
	return changed
}

func unknownArgs(sum *Summary, call *ssa.CallCommon, tok, derived, content map[ssa.Value]pset) bool {
	changed := false
	for _, arg := range call.Args {
		changed = sum.markUnknown(tok[arg]) || changed
		changed = sum.markUnknown(derived[arg]) || changed
		changed = sum.markUnknown(content[arg]) || changed
	}
	return changed
}

func resultCount(call *ssa.CallCommon) int {
	sig := call.Signature()
	if sig == nil || sig.Results() == nil {
		return 0
	}
	return sig.Results().Len()
}

func (s *Summary) addAlias(ids pset, result int) bool {
	changed := false
	for id := range ids {
		if id < 0 || id >= len(s.Params) {
			continue
		}
		if slices.Contains(s.Params[id].Alias, result) {
			continue
		}
		s.Params[id].Alias = append(s.Params[id].Alias, result)
		slices.Sort(s.Params[id].Alias)
		changed = true
	}
	return changed
}

func (s *Summary) addHolds(ids pset, result int) bool {
	changed := false
	for id := range ids {
		if id < 0 || id >= len(s.Params) || slices.Contains(s.Params[id].Holds, result) {
			continue
		}
		s.Params[id].Holds = append(s.Params[id].Holds, result)
		slices.Sort(s.Params[id].Holds)
		changed = true
	}
	return changed
}

func (s *Summary) raiseSide(ids pset, k escapeKind, content bool) bool {
	if k == escapeNone || len(ids) == 0 {
		return false
	}
	changed := false
	for id := range ids {
		if id < 0 || id >= len(s.Params) {
			continue
		}
		dst := &s.Params[id].Side
		if content {
			dst = &s.Params[id].Content
		}
		if uint8(k) > *dst {
			*dst = uint8(k)
			changed = true
		}
	}
	return changed
}

func (s *Summary) markWrites(ids pset) bool {
	changed := false
	for id := range ids {
		if id < 0 || id >= len(s.Params) || s.Params[id].Writes {
			continue
		}
		s.Params[id].Writes = true
		changed = true
	}
	return changed
}

func (s *Summary) markPinned(ids pset) bool {
	changed := false
	for id := range ids {
		if id < 0 || id >= len(s.Params) || s.Params[id].Pinned {
			continue
		}
		s.Params[id].Pinned = true
		changed = true
	}
	return changed
}

func (s *Summary) markUnknown(ids pset) bool {
	changed := false
	for id := range ids {
		if id < 0 || id >= len(s.Params) || s.Params[id].Unknown {
			continue
		}
		s.Params[id].Unknown = true
		changed = true
	}
	return changed
}

func mergedParam(targets []*ssa.Function, index int, lookup func(*ssa.Function) *Summary) (Param, bool) {
	// Відомий порожній набір цілей (unimplemented): виклик не виконується,
	// тож аргумент лише позичений.
	if len(targets) == 0 {
		return Param{}, true
	}
	var acc Param
	set := false
	for _, fn := range targets {
		s := lookup(fn)
		if s == nil || index >= len(s.Params) {
			return Param{Unknown: true}, true
		}
		item := s.Params[index]
		item.Alias = slices.Clone(item.Alias)
		item.Holds = slices.Clone(item.Holds)
		if !set {
			acc = item
			set = true
			continue
		}
		acc = mergeParam(acc, item)
	}
	return acc, set
}

func mergeParam(a, b Param) Param {
	if a.Unknown || b.Unknown {
		return Param{Unknown: true}
	}
	if b.Side > a.Side {
		a.Side = b.Side
	}
	if b.Content > a.Content {
		a.Content = b.Content
	}
	a.Writes = a.Writes || b.Writes
	a.Pinned = a.Pinned || b.Pinned
	for _, ri := range b.Alias {
		if slices.Contains(a.Alias, ri) {
			continue
		}
		a.Alias = append(a.Alias, ri)
	}
	slices.Sort(a.Alias)
	for _, ri := range b.Holds {
		if !slices.Contains(a.Holds, ri) {
			a.Holds = append(a.Holds, ri)
		}
	}
	slices.Sort(a.Holds)
	return a
}

func callTargets(call *ssa.CallCommon, concrete map[ssa.Value][]types.Type, knownFn map[ssa.Value][]*ssa.Function, prog *ssa.Program) ([]*ssa.Function, bool) {
	if _, ok := builtinName(call); ok {
		return nil, true
	}
	if fn := call.StaticCallee(); fn != nil {
		return []*ssa.Function{compiled(fn)}, true
	}
	if call.IsInvoke() {
		if call.Method != nil && unimplemented(prog, call.Method) {
			return nil, true
		}
		tys, ok := concrete[call.Value]
		if !ok || len(tys) == 0 || call.Method == nil {
			return nil, false
		}
		var out []*ssa.Function
		for _, typ := range tys {
			fn := methodFunc(prog, typ, call.Method)
			if fn == nil {
				return nil, false
			}
			out = append(out, compiled(fn))
		}
		return out, len(out) > 0
	}
	if fn, ok := call.Value.(*ssa.Function); ok {
		return []*ssa.Function{fn}, true
	}
	if clo, ok := call.Value.(*ssa.MakeClosure); ok {
		if fn, ok := clo.Fn.(*ssa.Function); ok {
			return []*ssa.Function{fn}, true
		}
	}
	fns, ok := knownFn[call.Value]
	out := make([]*ssa.Function, len(fns))
	for i, fn := range fns {
		out[i] = compiled(fn)
	}
	return out, ok && len(fns) > 0
}

func methodFunc(prog *ssa.Program, typ types.Type, method *types.Func) *ssa.Function {
	if prog == nil || method == nil {
		return nil
	}
	sel := types.NewMethodSet(typ).Lookup(method.Pkg(), method.Name())
	if sel == nil {
		if _, isPtr := typ.Underlying().(*types.Pointer); !isPtr {
			sel = types.NewMethodSet(types.NewPointer(typ)).Lookup(method.Pkg(), method.Name())
		}
	}
	if sel == nil {
		return nil
	}
	return prog.MethodValue(sel)
}

func localFacts(instrs []ssa.Instruction) (map[ssa.Value][]types.Type, map[ssa.Value][]*ssa.Function) {
	concrete := map[ssa.Value][]types.Type{}
	memT := map[ssa.Value][]types.Type{}
	knownFn := map[ssa.Value][]*ssa.Function{}
	memF := map[ssa.Value][]*ssa.Function{}
	users := map[ssa.Value][]ssa.Instruction{}
	var rands []*ssa.Value
	for _, instr := range instrs {
		rands = instr.Operands(rands[:0])
		for _, op := range rands {
			if op == nil || *op == nil {
				continue
			}
			users[*op] = append(users[*op], instr)
		}
	}
	queue := slices.Clone(instrs)
	inq := make(map[ssa.Instruction]bool, len(queue))
	for _, instr := range queue {
		inq[instr] = true
	}
	limit := min(len(instrs)*len(instrs)+8, 100000)
	for head := 0; head < len(queue); head++ {
		if head > limit {
			break
		}
		instr := queue[head]
		inq[instr] = false
		changed, addrs := stepFacts(instr, concrete, memT, knownFn, memF)
		if !changed {
			continue
		}
		wake := addrs
		if value, ok := instr.(ssa.Value); ok {
			wake = append(wake, value)
		}
		for _, v := range wake {
			for _, user := range users[v] {
				if inq[user] {
					continue
				}
				inq[user] = true
				queue = append(queue, user)
			}
		}
	}
	return concrete, knownFn
}

func stepFacts(instr ssa.Instruction, concrete, memT map[ssa.Value][]types.Type, knownFn, memF map[ssa.Value][]*ssa.Function) (bool, []ssa.Value) {
	switch in := instr.(type) {
	case *ssa.MakeInterface:
		return setTypes(concrete, in, []types.Type{in.X.Type()}), nil
	case *ssa.MakeClosure:
		fn, ok := in.Fn.(*ssa.Function)
		if !ok {
			return false, nil
		}
		return setFns(knownFn, in, []*ssa.Function{fn}), nil
	case *ssa.ChangeType:
		changed := false
		if tys, ok := concrete[in.X]; ok {
			changed = setTypes(concrete, in, tys)
		}
		if fn, ok := in.X.(*ssa.Function); ok {
			changed = setFns(knownFn, in, []*ssa.Function{fn}) || changed
		} else if fns, ok := knownFn[in.X]; ok {
			changed = setFns(knownFn, in, fns) || changed
		}
		return changed, nil
	case *ssa.Phi:
		changed := false
		if tys, ok := allTypes(in.Edges, concrete); ok {
			changed = setTypes(concrete, in, tys)
		}
		if fns, ok := allFns(in.Edges, knownFn); ok {
			changed = setFns(knownFn, in, fns) || changed
		}
		return changed, nil
	case *ssa.Store:
		changed := false
		if tys, ok := concrete[in.Val]; ok {
			changed = setTypes(memT, in.Addr, tys)
		}
		if fns, ok := knownFn[in.Val]; ok {
			changed = setFns(memF, in.Addr, fns) || changed
		}
		if !changed {
			return false, nil
		}
		return true, []ssa.Value{in.Addr}
	case *ssa.UnOp:
		if in.Op != token.MUL {
			return false, nil
		}
		changed := false
		if tys, ok := memT[in.X]; ok {
			changed = setTypes(concrete, in, tys)
		}
		if fns, ok := memF[in.X]; ok {
			changed = setFns(knownFn, in, fns) || changed
		}
		return changed, nil
	default:
		return false, nil
	}
}

func allTypes(edges []ssa.Value, known map[ssa.Value][]types.Type) ([]types.Type, bool) {
	if len(edges) == 0 {
		return nil, false
	}
	var out []types.Type
	for _, edge := range edges {
		tys, ok := known[edge]
		if !ok {
			return nil, false
		}
		out = unionTypes(out, tys)
	}
	return out, true
}

func allFns(edges []ssa.Value, known map[ssa.Value][]*ssa.Function) ([]*ssa.Function, bool) {
	if len(edges) == 0 {
		return nil, false
	}
	var out []*ssa.Function
	for _, edge := range edges {
		fns, ok := known[edge]
		if !ok {
			return nil, false
		}
		out = unionFns(out, fns)
	}
	return out, true
}

func setTypes(m map[ssa.Value][]types.Type, v ssa.Value, tys []types.Type) bool {
	if slices.Equal(m[v], tys) && (len(tys) > 0 || len(m[v]) > 0) {
		return false
	}
	if len(tys) == 0 && len(m[v]) == 0 {
		if _, ok := m[v]; ok {
			return false
		}
	}
	m[v] = slices.Clone(tys)
	return true
}

func setFns(m map[ssa.Value][]*ssa.Function, v ssa.Value, fns []*ssa.Function) bool {
	if slices.Equal(m[v], fns) && (len(fns) > 0 || len(m[v]) > 0) {
		if _, ok := m[v]; ok || len(fns) == 0 {
			if len(fns) == 0 {
				if _, ok := m[v]; ok {
					return false
				}
			} else if slices.Equal(m[v], fns) {
				return false
			}
		}
	}
	if slices.Equal(m[v], fns) {
		_, ok := m[v]
		if ok || len(fns) == 0 {
			return false
		}
	}
	m[v] = slices.Clone(fns)
	return true
}

func unionTypes(a, b []types.Type) []types.Type {
	out := slices.Clone(a)
	for _, item := range b {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

func unionFns(a, b []*ssa.Function) []*ssa.Function {
	out := slices.Clone(a)
	for _, item := range b {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

func unionAt(m map[ssa.Value]pset, v ssa.Value, src pset) bool {
	if v == nil || len(src) == 0 {
		return false
	}
	dst := m[v]
	if dst == nil {
		dst = pset{}
		m[v] = dst
	}
	changed := false
	for id := range src {
		if _, ok := dst[id]; ok {
			continue
		}
		dst[id] = struct{}{}
		changed = true
	}
	return changed
}

func mergeSets(a, b pset) pset {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := pset{}
	for id := range a {
		out[id] = struct{}{}
	}
	for id := range b {
		out[id] = struct{}{}
	}
	return out
}

func operandSets(instr ssa.Instruction, tok, derived map[ssa.Value]pset) (pset, pset) {
	var t, d pset
	for _, rand := range instr.Operands(nil) {
		if rand == nil || *rand == nil {
			continue
		}
		t = mergeSets(t, tok[*rand])
		d = mergeSets(d, derived[*rand])
	}
	return t, d
}

func flowsEqual(a, b []pset) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for id := range a[i] {
			if _, ok := b[i][id]; !ok {
				return false
			}
		}
	}
	return true
}

func addressBase(v ssa.Value) ssa.Value {
	seen := map[ssa.Value]bool{}
	for v != nil && !seen[v] {
		seen[v] = true
		switch x := v.(type) {
		case *ssa.FieldAddr:
			v = x.X
		case *ssa.IndexAddr:
			v = x.X
		case *ssa.Slice:
			v = x.X
		case *ssa.ChangeType:
			v = x.X
		case *ssa.Convert:
			v = x.X
		default:
			return v
		}
	}
	return v
}

func linkCallAliases(instrs []ssa.Instruction, pts map[ssa.Value]siteSet, v1 *v1Ctx) {
	var concrete map[ssa.Value][]types.Type
	var knownFn map[ssa.Value][]*ssa.Function
	if len(instrs) > 0 {
		got := v1.facts(instrs[0].Parent())
		concrete, knownFn = got.concrete, got.fns
	}
	extracts := map[*ssa.Call]map[int]*ssa.Extract{}
	for _, instr := range instrs {
		ex, ok := instr.(*ssa.Extract)
		if !ok {
			continue
		}
		call, ok := ex.Tuple.(*ssa.Call)
		if !ok {
			continue
		}
		if extracts[call] == nil {
			extracts[call] = map[int]*ssa.Extract{}
		}
		extracts[call][ex.Index] = ex
	}
	changed := true
	for changed {
		changed = false
		for _, instr := range instrs {
			call, ok := instr.(ssa.CallInstruction)
			if !ok {
				continue
			}
			if _, isGo := instr.(*ssa.Go); isGo {
				continue
			}
			common := call.Common()
			if _, builtin := builtinName(common); builtin {
				continue
			}
			targets, known := callTargets(common, concrete, knownFn, callerProg(instr))
			if !known {
				continue
			}
			nres := resultCount(common)
			for i, arg := range common.Args {
				ps, ok := mergedParam(targets, summaryIndex(common, i), func(fn *ssa.Function) *Summary {
					return summaryOf(v1, fn)
				})
				if !ok || ps.Unknown {
					continue
				}
				for _, ri := range ps.Alias {
					dst := resultValue(instr, ri, nres, extracts)
					if dst == nil {
						continue
					}
					if absorbSites(pts, dst, pts[arg]) {
						changed = true
					}
				}
				// Аргумент лежить у пам'яті результату: він — вміст власних
				// місць результату, а без них (результат не свіжий) — вміст
				// самого виклику, тож прочитане з результату тримає його місце.
				for _, ri := range ps.Holds {
					dst := resultValue(instr, ri, nres, extracts)
					if dst == nil || len(pts[arg]) == 0 {
						continue
					}
					holders := 0
					for obj := range pts[dst] {
						if _, own := pts[arg][obj]; own {
							continue
						}
						holders++
						if holdSites(v1, obj, pts[arg]) {
							changed = true
						}
					}
					if holders == 0 {
						if absorbSites(pts, dst, siteSet{instr: {}}) {
							changed = true
						}
						if holdSites(v1, instr, pts[arg]) {
							changed = true
						}
					}
				}
			}
		}
		grow := func(v ssa.Value, src siteSet) bool { return absorbSites(pts, v, src) }
		for _, instr := range instrs {
			if flow(instr, grow, pts) {
				changed = true
			}
			if memory(instr, pts, v1Contents(v1), grow, func(obj ssa.Instruction, src siteSet) bool {
				return holdSites(v1, obj, src)
			}) {
				changed = true
			}
			// append від аліасу виклику — той самий буфер, коли ємності
			// вистачає: без цього кроку результат губив місця аргументу.
			if builtinResult(instr, grow, pts) {
				changed = true
			}
		}
	}
}

func v1Contents(v1 *v1Ctx) map[ssa.Instruction]siteSet {
	if v1 == nil {
		return nil
	}
	return v1.contents
}

func holdSites(v1 *v1Ctx, obj ssa.Instruction, src siteSet) bool {
	if v1 == nil || obj == nil || len(src) == 0 {
		return false
	}
	if v1.contents == nil {
		v1.contents = map[ssa.Instruction]siteSet{}
	}
	dst := v1.contents[obj]
	if dst == nil {
		dst = siteSet{}
		v1.contents[obj] = dst
	}
	return dst.absorb(src)
}

func callerProg(instr ssa.Instruction) *ssa.Program {
	call, ok := instr.(ssa.CallInstruction)
	if !ok {
		return nil
	}
	if fn := call.Common().StaticCallee(); fn != nil {
		return fn.Prog
	}
	if parent := instr.Parent(); parent != nil {
		return parent.Prog
	}
	return nil
}

func (v1 *v1Ctx) facts(fn *ssa.Function) resolved {
	if v1 == nil {
		return resolved{}
	}
	if v1.seen == nil {
		v1.seen = map[*ssa.Function]resolved{}
	}
	return remember(v1.seen, fn)
}

func summaryOf(v1 *v1Ctx, fn *ssa.Function) *Summary {
	fn = compiled(fn)
	if v1 == nil || fn == nil {
		return unknownSummary(fn)
	}
	if s, ok := v1.sums[fn]; ok {
		return s
	}
	if fn.Object() != nil && declared(fn) {
		for item, s := range v1.sums {
			if item != nil && declared(item) && item.Object() == fn.Object() {
				return s
			}
		}
	}
	if v1.pass == nil {
		if s := publishedSummary(fn); s != nil {
			return s
		}
	}
	return importSummary(v1.pass, fn)
}

func resultValue(instr ssa.Instruction, index, nres int, extracts map[*ssa.Call]map[int]*ssa.Extract) ssa.Value {
	call, ok := instr.(*ssa.Call)
	if !ok || index < 0 || index >= nres {
		return nil
	}
	if nres == 1 {
		return call
	}
	// Виклик-інструкція не має Extract; nil *ssa.Extract в ssa.Value — не nil.
	if ex := extracts[call][index]; ex != nil {
		return ex
	}
	return nil
}

func absorbSites(pts map[ssa.Value]siteSet, v ssa.Value, src siteSet) bool {
	if v == nil || len(src) == 0 {
		return false
	}
	dst := pts[v]
	if dst == nil {
		dst = siteSet{}
		pts[v] = dst
	}
	return dst.absorb(src)
}

func (v1 *v1Ctx) transfer(instr ssa.Instruction, call *ssa.CallCommon, pts map[ssa.Value]siteSet, escape map[ssa.Instruction]escapeKind, notes map[ssa.Instruction]transferNote) {
	fn := instr.Parent()
	var prog *ssa.Program
	if fn != nil {
		prog = fn.Prog
	}
	got := v1.facts(fn)
	targets, known := callTargets(call, got.concrete, got.fns, prog)
	for i, arg := range call.Args {
		ps, ok := mergedParam(targets, summaryIndex(call, i), func(item *ssa.Function) *Summary { return summaryOf(v1, item) })
		if !known || !ok || ps.Unknown {
			raise(escape, notes, pts[arg], escapeCall, "shared")
			raiseHeld(v1, pts[arg], escape, notes, escapeCall, "shared")
			v1.blockDec(pts[arg])
			v1.blockHeld(pts[arg])
			continue
		}
		if ps.Side != 0 {
			word := transferWord(instr, pts[arg], pts)
			raise(escape, notes, pts[arg], escapeKind(ps.Side), word)
			v1.noteTransfer(instr, arg, pts[arg], word)
			v1.blockHeld(pts[arg])
		}
		if ps.Content != 0 {
			word := transferWord(instr, pts[arg], pts)
			raiseHeld(v1, pts[arg], escape, notes, escapeKind(ps.Content), word)
			for obj := range pts[arg] {
				v1.blockDec(v1.contents[obj])
			}
		}
	}
}

func (v1 *v1Ctx) blockDec(sites siteSet) {
	if v1 == nil || len(sites) == 0 {
		return
	}
	if v1.noDec == nil {
		v1.noDec = map[ssa.Instruction]bool{}
	}
	for site := range sites {
		v1.noDec[site] = true
	}
}

// blockHeld знімає Dec з усього, що досяжне з вмісту objs, крім самих objs.
// Callee, що зберіг об'єкт, тримає й те, на що він вказує (комірки
// замикання, поля), а звільнення об'єкта Dec вмісту не робить: як для
// return, на виході функції цим місцям Dec не ставиться.
func (v1 *v1Ctx) blockHeld(objs siteSet) {
	held := siteSet{}
	reach(held, heldBy(objs, v1.contents), v1.contents)
	for obj := range objs {
		delete(held, obj)
	}
	v1.blockDec(held)
}

func (v1 *v1Ctx) noteTransfer(call ssa.Instruction, arg ssa.Value, sites siteSet, word string) {
	if v1 == nil || len(sites) == 0 {
		return
	}
	if word == "move" || interiorPointer(arg) {
		v1.blockDec(sites)
		return
	}
	if word != "shared" {
		return
	}
	if v1.inc == nil {
		v1.inc = map[ssa.Instruction][]ssa.Value{}
	}
	for site := range sites {
		val, ok := site.(ssa.Value)
		if !ok {
			continue
		}
		// Місце з гілки, що не домінує над викликом: Inc поставити нікуди,
		// тож Dec теж немає — об'єкт лишається живим.
		if !dominates(site, call) {
			v1.blockDec(siteSet{site: {}})
			continue
		}
		v1.inc[call] = append(v1.inc[call], val)
	}
}

func raiseHeld(v1 *v1Ctx, objs siteSet, escape map[ssa.Instruction]escapeKind, notes map[ssa.Instruction]transferNote, k escapeKind, word string) {
	if v1 == nil {
		return
	}
	for obj := range objs {
		raise(escape, notes, v1.contents[obj], k, word)
	}
}

func transferWord(call ssa.Instruction, sites siteSet, pts map[ssa.Value]siteSet) string {
	if usedAfter(call, sites, pts) {
		return "shared"
	}
	return "move"
}

func usedAfter(call ssa.Instruction, sites siteSet, pts map[ssa.Value]siteSet) bool {
	if len(sites) == 0 {
		return false
	}
	after := instrsAfter(call)
	for value, set := range pts {
		if !intersects(set, sites) {
			continue
		}
		refs := value.Referrers()
		if refs == nil {
			continue
		}
		for _, ref := range *refs {
			if ref == call {
				continue
			}
			if _, ok := ref.(*ssa.DebugRef); ok {
				continue
			}
			if after[ref] {
				return true
			}
		}
	}
	return false
}

// cellLoads: для кожного завантаження з локальної комірки, яку лише пишуть і
// читають за її адресою (поля й елементи — теж), — значення записів, що
// досягають завантаження в CFG. Комірки, чия адреса йде кудись іще (виклик,
// запис, замикання), сюди не потрапляють: туди пише не лише Store.
func cellLoads(instrs []ssa.Instruction) map[*ssa.UnOp][]ssa.Value {
	out := map[*ssa.UnOp][]ssa.Value{}
	for _, instr := range instrs {
		alloc, ok := instr.(*ssa.Alloc)
		if !ok {
			continue
		}
		var stores []*ssa.Store
		var loads []*ssa.UnOp
		if !cellAccess(alloc, &stores, &loads) {
			continue
		}
		for _, store := range stores {
			blocks := blocksAfter(store.Block())
			before := slices.Index(store.Block().Instrs, ssa.Instruction(store))
			for _, load := range loads {
				if blocks[load.Block()] || load.Block() == store.Block() && before < slices.Index(load.Block().Instrs, ssa.Instruction(load)) {
					out[load] = append(out[load], store.Val)
				}
			}
		}
		for _, load := range loads {
			if out[load] == nil {
				out[load] = []ssa.Value{} // жоден запис не досягає: нуль
			}
		}
	}
	return out
}

// cellAccess збирає записи й завантаження за адресою addr; false, якщо
// адресу використано інакше.
func cellAccess(addr ssa.Value, stores *[]*ssa.Store, loads *[]*ssa.UnOp) bool {
	for _, ref := range *addr.Referrers() {
		switch ref := ref.(type) {
		case *ssa.Store:
			if ref.Val == addr {
				return false
			}
			*stores = append(*stores, ref)
		case *ssa.UnOp:
			if ref.Op != token.MUL {
				return false
			}
			*loads = append(*loads, ref)
		case *ssa.FieldAddr:
			if !cellAccess(ref, stores, loads) {
				return false
			}
		case *ssa.IndexAddr:
			if !cellAccess(ref, stores, loads) {
				return false
			}
		case *ssa.DebugRef:
		default:
			return false
		}
	}
	return true
}

// blocksAfter — блоки, досяжні з наступників block; сам block — лише через
// зворотне ребро.
func blocksAfter(block *ssa.BasicBlock) map[*ssa.BasicBlock]bool {
	seen := map[*ssa.BasicBlock]bool{}
	queue := slices.Clone(block.Succs)
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if seen[next] {
			continue
		}
		seen[next] = true
		queue = append(queue, next.Succs...)
	}
	return seen
}

func instrsAfter(call ssa.Instruction) map[ssa.Instruction]bool {
	out := map[ssa.Instruction]bool{}
	block := call.Block()
	if block == nil {
		return out
	}
	seen := false
	for _, instr := range block.Instrs {
		if seen {
			out[instr] = true
		}
		if instr == call {
			seen = true
		}
	}
	visited := map[*ssa.BasicBlock]bool{block: true}
	queue := append([]*ssa.BasicBlock{}, block.Succs...)
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if next == nil || visited[next] {
			continue
		}
		visited[next] = true
		for _, instr := range next.Instrs {
			out[instr] = true
		}
		queue = append(queue, next.Succs...)
	}
	return out
}

func markAppendAlias(instrs []ssa.Instruction, pts map[ssa.Value]siteSet, escape map[ssa.Instruction]escapeKind, notes map[ssa.Instruction]transferNote, v1 *v1Ctx) {
	for _, instr := range instrs {
		call, ok := instr.(*ssa.Call)
		if !ok {
			continue
		}
		name, ok := builtinName(&call.Call)
		if !ok || name != "append" || len(call.Call.Args) == 0 {
			continue
		}
		if !liveAliasAfter(call, pts) {
			continue
		}
		// Результат append теж не static: інакше компілятор звільнив би новий буфер
		// поруч із живим аліасом. blockDec не дає Dec ні результату, ні старому масиву.
		if escape[call] < escapeCall {
			raise(escape, notes, siteSet{call: {}}, escapeCall, "shared")
		}
		v1.blockDec(pts[call.Call.Args[0]])
		v1.blockDec(siteSet{call: {}})
		for site := range pts[call.Call.Args[0]] {
			if escape[site] < escapeCall {
				raise(escape, notes, siteSet{site: {}}, escapeCall, "shared")
			}
		}
	}
}

func liveAliasAfter(call *ssa.Call, pts map[ssa.Value]siteSet) bool {
	arg := call.Call.Args[0]
	sites := pts[arg]
	if len(sites) == 0 {
		return false
	}
	after := instrsAfter(call)
	for value, set := range pts {
		if !intersects(set, sites) || !definedBefore(value, call, after) {
			continue
		}
		refs := value.Referrers()
		if refs == nil {
			continue
		}
		for _, ref := range *refs {
			if ref == call {
				continue
			}
			if _, ok := ref.(*ssa.DebugRef); ok {
				continue
			}
			if after[ref] {
				return true
			}
		}
	}
	return false
}

func definedBefore(value ssa.Value, call ssa.Instruction, after map[ssa.Instruction]bool) bool {
	instr, ok := value.(ssa.Instruction)
	if !ok {
		return true
	}
	if instr == call {
		return false
	}
	return !after[instr]
}

func intersects(a, b siteSet) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	for site := range a {
		if _, ok := b[site]; ok {
			return true
		}
	}
	return false
}

// dominates: значення site визначене на кожному шляху до instr.
func dominates(site, instr ssa.Instruction) bool {
	sb, ib := site.Block(), instr.Block()
	if sb == nil || ib == nil || sb.Parent() != ib.Parent() {
		return false
	}
	if sb != ib {
		return sb.Dominates(ib)
	}
	for _, x := range sb.Instrs {
		switch x {
		case site:
			return true
		case instr:
			return false
		}
	}
	return false
}
