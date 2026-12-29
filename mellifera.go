package mellifera

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

const (
	MAX_INDEX_INTEGER = 2147483647        // 2**31 - 1
	MAX_SAFE_INTEGER  = +9007199254740991 // +(2**53 - 1)
	MIN_SAFE_INTEGER  = -9007199254740991 // -(2**53 - 1)
)

var reIntegerDec = regexp.MustCompile(`^\d+`)
var reIntegerDecFullmatch = regexp.MustCompile(`^\d+$`)
var reIntegerBin = regexp.MustCompile(`^0b[01]+`)
var reIntegerBinFullmatch = regexp.MustCompile(`^0b[01]+$`)
var reIntegerOct = regexp.MustCompile(`^0o[0-7]+`)
var reIntegerOctFullmatch = regexp.MustCompile(`^0o[0-7]+$`)
var reIntegerHex = regexp.MustCompile(`^0x[0-9a-fA-F]+`)
var reIntegerHexFullmatch = regexp.MustCompile(`^0x[0-9a-fA-F]+$`)
var reNumberDec = regexp.MustCompile(`^\d+(\.\d+)?`)
var reNumberDecFullmatch = regexp.MustCompile(`^\d+(\.\d+)?$`)

func escape(s string) string {
	var sb strings.Builder
	index := 0

	for {
		r, size := utf8.DecodeRuneInString(s[index:])

		if r == utf8.RuneError && size == 0 {
			break
		}
		if r == utf8.RuneError && size == 1 {
			sb.WriteString(fmt.Sprintf("\\x%02x", s[index]))
			index += 1
			continue
		}

		if r == '\t' {
			sb.WriteString("\\t")
			index += size
			continue
		}
		if r == '\n' {
			sb.WriteString("\\n")
			index += size
			continue
		}
		if r == '"' {
			sb.WriteString("\\\"")
			index += size
			continue
		}
		if r == '\\' {
			sb.WriteString("\\\\")
			index += size
			continue
		}
		if !unicode.IsPrint(r) {
			for range size {
				sb.WriteString(fmt.Sprintf("\\x%02x", s[index]))
				index += 1
			}
			continue
		}

		sb.WriteRune(r)
		index += size
	}

	return sb.String()
}

func quote(s string) string {
	if strings.Contains(s, "`") {
		return fmt.Sprintf(`"%s"`, s)
	}
	return fmt.Sprintf("`%s`", s)
}

// FNV-1a
func fnv1a(s string) uint64 {
	var hash uint64 = 14695981039346656037 // FNV_offset_basis
	for i := 0; i < len(s); i += 1 {
		hash ^= uint64(s[i])
		hash *= 1099511628211 // FNV_prime
	}
	return hash
}

// MurmurHash3 64-bit finalization mix
func fmix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

type Value interface {
	Typename() string
	String() string
	Meta(ctx *Context) *Map
	Take() Value
	Copy() Value
	CopyOnWrite()
	Freeze() Value
	IsImmutable() bool
	Hash() uint64
	Equal(Value) bool
	CombEncode(e *CombEncoder) error
}

func MetaFunction(ctx *Context, value Value, name Value) (Value, bool) {
	meta := value.Meta(ctx)
	if meta == nil {
		return nil, false
	}
	function, ok := meta.Lookup(name)
	if !ok {
		return nil, false
	}
	if _, ok := function.(*Function); ok {
		return function, true
	}
	if _, ok := function.(*Builtin); ok {
		return function, true
	}
	return nil, false
}

func ValueAsSafeInteger(value Value) (int64, error) {
	number, ok := value.(*Number)
	if !ok {
		return 0, fmt.Errorf("cannot convert %s into an integer", value.Typename())
	}
	if math.IsInf(number.data, 0) || math.IsNaN(number.data) {
		return 0, fmt.Errorf("cannot convert %v into an integer", value)
	}
	truncated := math.Trunc(number.data)
	if truncated != number.data {
		return 0, fmt.Errorf("cannot convert %v into an integer without truncation", value)
	}
	if truncated < MIN_SAFE_INTEGER || truncated > MAX_SAFE_INTEGER {
		return 0, fmt.Errorf("integer %v is outside the safe integer range", value)
	}
	return int64(truncated), nil
}

func ValueAsIndex(value Value) (int, error) {
	number, ok := value.(*Number)
	if !ok {
		return 0, fmt.Errorf("cannot convert %s into an integer", value.Typename())
	}
	if math.IsInf(number.data, 0) || math.IsNaN(number.data) {
		return 0, fmt.Errorf("cannot convert %v into an integer", value)
	}
	truncated := math.Trunc(number.data)
	if truncated != number.data {
		return 0, fmt.Errorf("cannot convert %v into an integer without truncation", value)
	}
	if truncated < 0 || truncated > MAX_INDEX_INTEGER {
		return 0, fmt.Errorf("integer %v is outside the indexable integer range", value)
	}
	return int(truncated), nil
}

// Internal optimization allowing for a freshly-evaluated rvalue to be directly
// moved into a store (a la std::move) without requiring an extra Copy()
// operation:
//
//	let x = ["foo", "bar", "baz"]; # rvalue stored in the environment
//	v[0] = {"abc": 123};           # rvalue stored in a container
//	m["foo"] = bar;                # lvalue copied into a container
//
// If the provided argument is a free value, then that value is returned
// verbatim ready to have its ownership transferred via a Take() operation.
//
// If the provided argument is an owned value then it is copied, ensuring that
// the invariant of at most one owner per value is upheld.
//
// Callers must guarantee that the provided argument is relinquished as part of
// the function invocation. Since it is unknown whether the value returned is
// the same as the input argument or a copy, invoking moveOrCopy() MUST be
// treated strictly as if the value was moved and not copied, otherwise there
// is the possibility that the original value and the moveOrCopy()-ed result
// could alias.
func moveOrCopy(value Value) Value {
	switch v := value.(type) {
	case *Vector:
		if v.state == containerStateFree && (v.data == nil || v.data.refs == 0) {
			return value // move
		}
	case *Map:
		if v.state == containerStateFree && (v.data == nil || v.data.refs == 0) {
			return value // move
		}
	case *Set:
		if v.state == containerStateFree && (v.data == nil || v.data.refs == 0) {
			return value // move
		}
	}

	// immutable values => Copy() returning immutable identity
	//   mutable values => Copy() returning mutable value with unique data
	return value.Copy()
}

// Decrement the shared use count of the underlying shared data held by this
// value. This operation is only valid when it is known that the marked value
// is *guaranteed* to be currently unreachable.
func unmarkUsed(value Value) {
	switch v := value.(type) {
	case *Vector:
		if v.data != nil && !v.IsImmutable() {
			v.data.uses -= 1
		}
	case *Map:
		if v.data != nil && !v.IsImmutable() {
			v.data.uses -= 1
		}
	case *Set:
		if v.data != nil && !v.IsImmutable() {
			v.data.uses -= 1
		}
	}
}

// Increment the reference count of the underlying shared data held by this
// value to signal that there is an access path to that data through a
// reference.
func markReferenced(value Value) {
	switch v := value.(type) {
	case *Vector:
		if v.data == nil {
			v.data = &vectorData{uses: 1}
		}
		v.data.refs += 1
	case *Map:
		if v.data == nil {
			v.data = &mapData{uses: 1}
		}
		v.data.refs += 1
	case *Set:
		if v.data == nil {
			v.data = &setData{uses: 1}
		}
		v.data.refs += 1
	}
}

// Decrement the reference count of the underlying shared data held by this
// value. This operation is only valid when it is known that the referenced
// value was previously marked with markReferenced(), and that all references
// to the value are *guaranteed* to be currently unreachable.
func unmarkReferenced(value Value) {
	switch v := value.(type) {
	case *Vector:
		if v.data != nil {
			v.data.refs -= 1
		}
	case *Map:
		if v.data != nil {
			v.data.refs -= 1
		}
	case *Set:
		if v.data != nil {
			v.data.refs -= 1
		}
	}
}

// Reports whether a callable's implicit `self` argument is passed by reference
// in a function call with a dot access expression as the left hand side of
// that expression.
//
// function(self) { ... }   # pass by value
// function.&(self) { ... } # pass by reference
func callableSelfIsPassedByReference(function Value) bool {
	switch f := function.(type) {
	case *Function:
		return f.ast.SelfByReference
	case *Builtin:
		return f.byRef
	default:
		return false
	}
}

// Convert the provided value into a string, passing a copy of the value to the
// value's into_string() metafunction if one is defined, or using default value
// stringification otherwise.
//
// Produces an error if an into_string() metafunction is not defined with
// function(self) { ... } taking self by value, or if the into_string()
// metafunction returns a non-string value.
func (ctx *Context) ValueIntoString(location *SourceLocation, value Value) (*String, error) {
	if metaFunction, ok := MetaFunction(ctx, value, ctx.constStringIntoString); ok {
		if callableSelfIsPassedByReference(metaFunction) {
			return nil, NewError(
				location,
				ctx.NewStringf("metafunction %v must pass receiver argument self by value", metaFunction),
			)
		}
		result, err := call(ctx, location, metaFunction, []Value{value.Copy()})
		if err != nil {
			return nil, err
		}
		resultString, ok := result.(*String)
		if !ok {
			return nil, NewError(
				location,
				ctx.NewStringf("metafunction %v returned %v", metaFunction, result),
			)
		}
		return resultString.Copy().(*String), nil
	}

	if valueString, ok := value.(*String); ok {
		return valueString.Copy().(*String), nil
	}

	return ctx.NewString(value.String()), nil
}

type CombEncoder struct {
	w           io.Writer
	err         error // Internal sticky error.
	indentLevel int   // Number of times the indent text is written before the main text per line.

	// Indent before the first element on a new line.
	// Optional: nil implies single-line default formatting.
	// [
	//     "foo",
	//     "bar",
	//     "baz"
	// ]
	// ^^^^
	//  \\\\______ indent of "    "
	Indent *string
	// Space separator between elements.
	//
	// ["foo", "bar", "baz"]
	//        ^      ^
	//         \______\_________ separator of " "
	// {"foo": 123, "bar": 456}
	//        ^    ^      ^
	//         \____\______\____ separator of " "
	Separator string
}

func NewCombEncoder(w io.Writer) *CombEncoder {
	return &CombEncoder{
		w:           w,
		err:         nil,
		indentLevel: 0,

		Indent:    nil,
		Separator: "",
	}
}

func (e *CombEncoder) writeString(s string) error {
	if e.err != nil {
		return e.err
	}

	_, e.err = e.w.Write([]byte(s))

	return e.err
}

func (e *CombEncoder) writeIndent(s string) error {
	if e.Indent != nil {
		for range e.indentLevel {
			_ = e.writeString(*e.Indent)
		}
	}

	_ = e.writeString(s)

	return e.err
}

func (e *CombEncoder) writeEndOfLine() error {
	if e.Indent != nil {
		_ = e.writeString("\n")
	} else {
		_ = e.writeString(e.Separator)
	}

	return e.err
}

type Context struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// Builtin Type Metamaps
	functionMeta  *Map
	booleanMeta   *Map
	numberMeta    *Map
	stringMeta    *Map
	regexpMeta    *Map
	vectorMeta    *Map
	mapMeta       *Map
	setMeta       *Map
	referenceMeta *Map

	// Null Singleton
	Null *Null

	// Boolean Singletons
	True  *Boolean
	False *Boolean

	// Base Environment
	BaseEnvironment *Environment

	// Context-Specific Random Number Generation State
	rng *rand.Rand

	// Miscellaneous State and Definitions
	importFileCache       map[string]Value
	identifierCache       map[string]*String
	constStringIntoString *String
	constStringNext       *String
	constStringKey        *String
	constStringValue      *String
	callDepth             int
}

func NewContext() *Context {
	ctx := &Context{}

	ctx.Stdin = os.Stdin
	ctx.Stdout = os.Stdout
	ctx.Stderr = os.Stderr

	ctx.functionMeta = ctx.NewMetaMapOrPanic("function", nil)
	ctx.booleanMeta = ctx.NewMetaMapOrPanic("boolean", []MapPair{
		{ctx.NewString("init"), BuiltinBooleanInit(ctx)},
	})
	ctx.numberMeta = ctx.NewMetaMapOrPanic("number", []MapPair{
		{ctx.NewString("MAX_SAFE_INTEGER"), ctx.NewNumber(MAX_SAFE_INTEGER)},
		{ctx.NewString("MIN_SAFE_INTEGER"), ctx.NewNumber(MIN_SAFE_INTEGER)},
		{ctx.NewString("init"), BuiltinNumberInit(ctx)},
		{ctx.NewString("is_nan"), BuiltinNumberIsNan(ctx)},
		{ctx.NewString("is_inf"), BuiltinNumberIsInf(ctx)},
		{ctx.NewString("is_finite"), BuiltinNumberIsFinite(ctx)},
		{ctx.NewString("is_integer"), BuiltinNumberIsInteger(ctx)},
		{ctx.NewString("format"), BuiltinNumberFormat(ctx)},
		{ctx.NewString("fixed"), BuiltinNumberFixed(ctx)},
		{ctx.NewString("trunc"), BuiltinNumberTrunc(ctx)},
		{ctx.NewString("round"), BuiltinNumberRound(ctx)},
		{ctx.NewString("floor"), BuiltinNumberFloor(ctx)},
		{ctx.NewString("ceil"), BuiltinNumberCeil(ctx)},
	})
	ctx.stringMeta = ctx.NewMetaMapOrPanic("string", []MapPair{
		{ctx.NewString("init"), BuiltinStringInit(ctx)},
		{ctx.NewString("bytes"), BuiltinStringBytes(ctx)},
		{ctx.NewString("runes"), BuiltinStringRunes(ctx)},
		{ctx.NewString("count"), BuiltinStringCount(ctx)},
		{ctx.NewString("is_empty"), BuiltinStringIsEmpty(ctx)},
		{ctx.NewString("contains"), BuiltinStringContains(ctx)},
		{ctx.NewString("starts_with"), BuiltinStringStartsWith(ctx)},
		{ctx.NewString("ends_with"), BuiltinStringEndsWith(ctx)},
		{ctx.NewString("trim"), BuiltinStringTrim(ctx)},
		{ctx.NewString("find"), BuiltinStringFind(ctx)},
		{ctx.NewString("rfind"), BuiltinStringRfind(ctx)},
		{ctx.NewString("slice"), BuiltinStringSlice(ctx)},
		{ctx.NewString("split"), BuiltinStringSplit(ctx)},
		{ctx.NewString("join"), BuiltinStringJoin(ctx)},
		{ctx.NewString("cut"), BuiltinStringCut(ctx)},
		{ctx.NewString("repeat"), BuiltinStringRepeat(ctx)},
		{ctx.NewString("replace"), BuiltinStringReplace(ctx)},
		{ctx.NewString("to_title"), BuiltinStringToTitle(ctx)},
		{ctx.NewString("to_upper"), BuiltinStringToUpper(ctx)},
		{ctx.NewString("to_lower"), BuiltinStringToLower(ctx)},
	})
	ctx.regexpMeta = ctx.NewMetaMapOrPanic("regexp", []MapPair{
		{ctx.NewString("init"), BuiltinRegexpInit(ctx)},
		{ctx.NewString("match"), BuiltinRegexpMatch(ctx)},
		{ctx.NewString("match_all"), BuiltinRegexpMatchAll(ctx)},
		{ctx.NewString("split"), BuiltinRegexpSplit(ctx)},
		{ctx.NewString("replace"), BuiltinRegexpReplace(ctx)},
	})
	ctx.vectorMeta = ctx.NewMetaMapOrPanic("vector", []MapPair{
		{ctx.NewString("init"), BuiltinVectorInit(ctx)},
		{ctx.NewString("count"), BuiltinVectorCount(ctx)},
		{ctx.NewString("is_empty"), BuiltinVectorIsEmpty(ctx)},
		{ctx.NewString("contains"), BuiltinVectorContains(ctx)},
		{ctx.NewString("insert"), BuiltinVectorInsert(ctx)},
		{ctx.NewString("remove"), BuiltinVectorRemove(ctx)},
		{ctx.NewString("push"), BuiltinVectorPush(ctx)},
		{ctx.NewString("pop"), BuiltinVectorPop(ctx)},
		{ctx.NewString("any"), BuiltinVectorAny(ctx)},
		{ctx.NewString("all"), BuiltinVectorAll(ctx)},
		{ctx.NewString("map"), BuiltinVectorMap(ctx)},
		{ctx.NewString("filter"), BuiltinVectorFilter(ctx)},
		{ctx.NewString("reduce"), BuiltinVectorReduce(ctx)},
		{ctx.NewString("fold"), BuiltinVectorFold(ctx)},
		{ctx.NewString("find"), BuiltinVectorFind(ctx)},
		{ctx.NewString("rfind"), BuiltinVectorRfind(ctx)},
		{ctx.NewString("slice"), BuiltinVectorSlice(ctx)},
		{ctx.NewString("repeat"), BuiltinVectorRepeat(ctx)},
		{ctx.NewString("reversed"), BuiltinVectorReversed(ctx)},
		{ctx.NewString("sorted"), ctx.NewNull()},        // deferred instantiation
		{ctx.NewString("sorted_by"), ctx.NewNull()},     // deferred instantiation
		{ctx.NewString("into_iterator"), ctx.NewNull()}, // deferred instantiation
		{ctx.NewString("into_vector"), BuiltinVectorIntoVector(ctx)},
		{ctx.NewString("into_map"), ctx.NewNull()}, // deferred instantiation
		{ctx.NewString("into_set"), ctx.NewNull()}, // deferred instantiation
	})
	ctx.mapMeta = ctx.NewMetaMapOrPanic("map", []MapPair{
		{ctx.NewString("init"), BuiltinMapInit(ctx)},
		{ctx.NewString("count"), BuiltinMapCount(ctx)},
		{ctx.NewString("is_empty"), BuiltinMapIsEmpty(ctx)},
		{ctx.NewString("contains"), BuiltinMapContains(ctx)},
		{ctx.NewString("insert"), BuiltinMapInsert(ctx)},
		{ctx.NewString("remove"), BuiltinMapRemove(ctx)},
		{ctx.NewString("any"), BuiltinMapAny(ctx)},
		{ctx.NewString("all"), BuiltinMapAll(ctx)},
		{ctx.NewString("map"), BuiltinMapMap(ctx)},
		{ctx.NewString("filter"), BuiltinMapFilter(ctx)},
		{ctx.NewString("get"), BuiltinMapGet(ctx)},
		{ctx.NewString("keys"), BuiltinMapKeys(ctx)},
		{ctx.NewString("values"), BuiltinMapValues(ctx)},
		{ctx.NewString("pairs"), BuiltinMapPairs(ctx)},
		{ctx.NewString("union"), ctx.NewNull()},         // deferred instantiation
		{ctx.NewString("into_iterator"), ctx.NewNull()}, // deferred instantiation
		{ctx.NewString("into_vector"), ctx.NewNull()},   // deferred instantiation
		{ctx.NewString("into_map"), BuiltinMapIntoMap(ctx)},
		{ctx.NewString("into_set"), ctx.NewNull()}, // deferred instantiation
	})
	ctx.setMeta = ctx.NewMetaMapOrPanic("set", []MapPair{
		{ctx.NewString("init"), BuiltinSetInit(ctx)},
		{ctx.NewString("count"), BuiltinSetCount(ctx)},
		{ctx.NewString("is_empty"), BuiltinSetIsEmpty(ctx)},
		{ctx.NewString("contains"), BuiltinSetContains(ctx)},
		{ctx.NewString("insert"), BuiltinSetInsert(ctx)},
		{ctx.NewString("remove"), BuiltinSetRemove(ctx)},
		{ctx.NewString("any"), BuiltinSetAny(ctx)},
		{ctx.NewString("all"), BuiltinSetAll(ctx)},
		{ctx.NewString("map"), BuiltinSetMap(ctx)},
		{ctx.NewString("filter"), BuiltinSetFilter(ctx)},
		{ctx.NewString("reduce"), BuiltinSetReduce(ctx)},
		{ctx.NewString("fold"), BuiltinSetFold(ctx)},
		{ctx.NewString("union"), ctx.NewNull()},         // deferred instantiation
		{ctx.NewString("intersection"), ctx.NewNull()},  // deferred instantiation
		{ctx.NewString("difference"), ctx.NewNull()},    // deferred instantiation
		{ctx.NewString("into_iterator"), ctx.NewNull()}, // deferred instantiation
		{ctx.NewString("into_vector"), ctx.NewNull()},   // deferred instantiation
		{ctx.NewString("into_map"), ctx.NewNull()},      // deferred instantiation
		{ctx.NewString("into_set"), BuiltinSetIntoSet(ctx)},
	})
	ctx.referenceMeta = ctx.NewMetaMapOrPanic("reference", nil)

	// Fix the metamaps for core types, some of which are initialized before
	// the map metamap is itself initialized.
	ctx.functionMeta.meta = ctx.mapMeta
	ctx.booleanMeta.meta = ctx.mapMeta
	ctx.numberMeta.meta = ctx.mapMeta
	ctx.stringMeta.meta = ctx.mapMeta
	ctx.regexpMeta.meta = ctx.mapMeta
	ctx.vectorMeta.meta = ctx.mapMeta
	ctx.mapMeta.meta = ctx.mapMeta
	ctx.setMeta.meta = ctx.mapMeta
	ctx.referenceMeta.meta = ctx.mapMeta

	ctx.Null = &Null{}

	ctx.True = &Boolean{true}
	ctx.False = &Boolean{false}

	ctx.BaseEnvironment = NewEnvironment(nil)

	seed := rand.Uint64() // random initial rng seed
	ctx.rng = rand.New(rand.NewPCG(seed, seed))

	ctx.importFileCache = map[string]Value{}
	ctx.identifierCache = map[string]*String{}
	ctx.constStringIntoString = ctx.NewString("into_string")
	ctx.constStringNext = ctx.NewString("next")
	ctx.constStringKey = ctx.NewString("key")
	ctx.constStringValue = ctx.NewString("value")
	ctx.callDepth = 0

	ctx.BaseEnvironment.Let("boolean", ctx.booleanMeta)
	ctx.BaseEnvironment.Let("number", ctx.numberMeta)
	ctx.BaseEnvironment.Let("string", ctx.stringMeta)
	ctx.BaseEnvironment.Let("regexp", ctx.regexpMeta)
	ctx.BaseEnvironment.Let("vector", ctx.vectorMeta)
	ctx.BaseEnvironment.Let("map", ctx.mapMeta)
	ctx.BaseEnvironment.Let("set", ctx.setMeta)
	ctx.BaseEnvironment.Let("reference", ctx.referenceMeta)
	ctx.BaseEnvironment.Let("iterator", ctx.NewValueFromSourceOrPanic("", _ITERATOR_SOURCE))
	ctx.BaseEnvironment.Let("NaN", ctx.NewNumber(math.NaN()))
	ctx.BaseEnvironment.Let("Inf", ctx.NewNumber(math.Inf(+1)))
	ctx.BaseEnvironment.Let("assert", BuiltinAssert(ctx))
	ctx.BaseEnvironment.Let("typeof", BuiltinTypeof(ctx))
	ctx.BaseEnvironment.Let("typename", BuiltinTypename(ctx))
	ctx.BaseEnvironment.Let("repr", BuiltinRepr(ctx))
	ctx.BaseEnvironment.Let("dump", BuiltinDump(ctx))
	ctx.BaseEnvironment.Let("dumpln", BuiltinDumpln(ctx))
	ctx.BaseEnvironment.Let("print", BuiltinPrint(ctx))
	ctx.BaseEnvironment.Let("println", BuiltinPrintln(ctx))
	ctx.BaseEnvironment.Let("eprint", BuiltinEprint(ctx))
	ctx.BaseEnvironment.Let("eprintln", BuiltinEprintln(ctx))
	ctx.BaseEnvironment.Let("range", ctx.NewNull()) // deferred instantiation
	ctx.BaseEnvironment.Let("min", BuiltinMin(ctx))
	ctx.BaseEnvironment.Let("max", BuiltinMax(ctx))
	ctx.BaseEnvironment.Let("comb", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("decode"), BuiltinCombDecode(ctx)},
		{ctx.NewString("encode"), BuiltinCombEncode(ctx)},
		{ctx.NewString("encode_ex"), BuiltinCombEncodeEx(ctx)},
	}).Freeze())
	ctx.BaseEnvironment.Let("html", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("escape"), BuiltinHtmlEscape(ctx)},
	}).Freeze())
	ctx.BaseEnvironment.Let("json", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("decode"), BuiltinJsonDecode(ctx)},
		{ctx.NewString("encode"), BuiltinJsonEncode(ctx)},
	}).Freeze())
	ctx.BaseEnvironment.Let("math", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("e"), ctx.NewNumber(math.E)},
		{ctx.NewString("pi"), ctx.NewNumber(math.Pi)},
		{ctx.NewString("is_nan"), BuiltinMathIsNaN(ctx)},
		{ctx.NewString("is_inf"), BuiltinMathIsInf(ctx)},
		{ctx.NewString("is_finite"), BuiltinMathIsFinite(ctx)},
		{ctx.NewString("is_integer"), BuiltinMathIsInteger(ctx)},
		{ctx.NewString("sign"), BuiltinMathSign(ctx)},
		{ctx.NewString("copy_sign"), BuiltinMathCopySign(ctx)},
		{ctx.NewString("trunc"), BuiltinMathTrunc(ctx)},
		{ctx.NewString("round"), BuiltinMathRound(ctx)},
		{ctx.NewString("floor"), BuiltinMathFloor(ctx)},
		{ctx.NewString("ceil"), BuiltinMathCeil(ctx)},
		{ctx.NewString("abs"), BuiltinMathAbs(ctx)},
		{ctx.NewString("mod"), BuiltinMathMod(ctx)},
		{ctx.NewString("rem"), BuiltinMathRem(ctx)},
		{ctx.NewString("exp"), BuiltinMathExp(ctx)},
		{ctx.NewString("exp2"), BuiltinMathExp2(ctx)},
		{ctx.NewString("exp10"), BuiltinMathExp10(ctx)},
		{ctx.NewString("log"), BuiltinMathLog(ctx)},
		{ctx.NewString("log2"), BuiltinMathLog2(ctx)},
		{ctx.NewString("log10"), BuiltinMathLog10(ctx)},
		{ctx.NewString("pow"), BuiltinMathPow(ctx)},
		{ctx.NewString("sqrt"), BuiltinMathSqrt(ctx)},
		{ctx.NewString("cbrt"), BuiltinMathCbrt(ctx)},
		{ctx.NewString("clamp"), BuiltinMathClamp(ctx)},
		{ctx.NewString("sin"), BuiltinMathSin(ctx)},
		{ctx.NewString("cos"), BuiltinMathCos(ctx)},
		{ctx.NewString("tan"), BuiltinMathTan(ctx)},
		{ctx.NewString("asin"), BuiltinMathAsin(ctx)},
		{ctx.NewString("acos"), BuiltinMathAcos(ctx)},
		{ctx.NewString("atan"), BuiltinMathAtan(ctx)},
		{ctx.NewString("atan2"), BuiltinMathAtan2(ctx)},
		{ctx.NewString("sinh"), BuiltinMathSinh(ctx)},
		{ctx.NewString("cosh"), BuiltinMathCosh(ctx)},
		{ctx.NewString("tanh"), BuiltinMathTanh(ctx)},
		{ctx.NewString("asinh"), BuiltinMathAsinh(ctx)},
		{ctx.NewString("acosh"), BuiltinMathAcosh(ctx)},
		{ctx.NewString("atanh"), BuiltinMathAtanh(ctx)},
		{ctx.NewString("sum"), BuiltinMathSum(ctx)},
		{ctx.NewString("product"), BuiltinMathProduct(ctx)},
	}).Freeze())
	ctx.BaseEnvironment.Let("random", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("seed"), BuiltinRandomSeed(ctx)},
		{ctx.NewString("integer"), BuiltinRandomInteger(ctx)},
	}).Freeze())
	ctx.BaseEnvironment.Let("re", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("match"), BuiltinReMatch(ctx)},
		{ctx.NewString("match_all"), BuiltinReMatchAll(ctx)},
		{ctx.NewString("split"), BuiltinReSplit(ctx)},
		{ctx.NewString("replace"), BuiltinReReplace(ctx)},
	}).Freeze())
	ctx.BaseEnvironment.Let("ty", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("is"), BuiltinTyIs(ctx)},
		{ctx.NewString("is_null"), BuiltinTyIsNull(ctx)},
		{ctx.NewString("is_boolean"), BuiltinTyIsBoolean(ctx)},
		{ctx.NewString("is_number"), BuiltinTyIsNumber(ctx)},
		{ctx.NewString("is_string"), BuiltinTyIsString(ctx)},
		{ctx.NewString("is_regexp"), BuiltinTyIsRegexp(ctx)},
		{ctx.NewString("is_vector"), BuiltinTyIsVector(ctx)},
		{ctx.NewString("is_map"), BuiltinTyIsMap(ctx)},
		{ctx.NewString("is_set"), BuiltinTyIsSet(ctx)},
		{ctx.NewString("is_reference"), BuiltinTyIsReference(ctx)},
		{ctx.NewString("is_function"), BuiltinTyIsFunction(ctx)},
	}).Freeze())
	ctx.BaseEnvironment.Let("utf8", ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("is_valid"), BuiltinUTF8IsValid(ctx)},
		{ctx.NewString("code_point"), BuiltinUTF8CodePoint(ctx)},
		{ctx.NewString("code_points"), BuiltinUTF8CodePoints(ctx)},
		{ctx.NewString("string"), BuiltinUTF8String(ctx)},
	}).Freeze())

	// Initialize builtins from source with deferred instantiation.
	ctx.vectorMeta.data.hmap.insert(ctx.NewString("sorted"), BuiltinVectorSorted(ctx))
	ctx.vectorMeta.data.hmap.insert(ctx.NewString("sorted_by"), BuiltinVectorSortedBy(ctx))
	ctx.vectorMeta.data.hmap.insert(ctx.NewString("into_iterator"), BuiltinVectorIntoIterator(ctx))
	ctx.vectorMeta.data.hmap.insert(ctx.NewString("into_map"), BuiltinVectorIntoMap(ctx))
	ctx.vectorMeta.data.hmap.insert(ctx.NewString("into_set"), BuiltinVectorIntoSet(ctx))
	ctx.mapMeta.data.hmap.insert(ctx.NewString("union"), BuiltinMapUnion(ctx))
	ctx.mapMeta.data.hmap.insert(ctx.NewString("into_iterator"), BuiltinMapIntoIterator(ctx))
	ctx.mapMeta.data.hmap.insert(ctx.NewString("into_vector"), BuiltinMapIntoVector(ctx))
	ctx.mapMeta.data.hmap.insert(ctx.NewString("into_set"), BuiltinMapIntoSet(ctx))
	ctx.setMeta.data.hmap.insert(ctx.NewString("union"), BuiltinSetUnion(ctx))
	ctx.setMeta.data.hmap.insert(ctx.NewString("intersection"), BuiltinSetIntersection(ctx))
	ctx.setMeta.data.hmap.insert(ctx.NewString("difference"), BuiltinSetDifference(ctx))
	ctx.setMeta.data.hmap.insert(ctx.NewString("into_iterator"), BuiltinSetIntoIterator(ctx))
	ctx.setMeta.data.hmap.insert(ctx.NewString("into_vector"), BuiltinSetIntoVector(ctx))
	ctx.setMeta.data.hmap.insert(ctx.NewString("into_map"), BuiltinSetIntoMap(ctx))
	_ = ctx.BaseEnvironment.Set("range", BuiltinRange(ctx))

	return ctx
}

// Returns the null singleton.
func (ctx *Context) NewNull() *Null {
	return ctx.Null
}

// Returns the true or false singleton based on the provided boolean value.
func (ctx *Context) NewBoolean(data bool) *Boolean {
	if data {
		return ctx.True
	}
	return ctx.False
}

// Create a new number with the provided IEEE-754 double-precision floating
// point value.
func (ctx *Context) NewNumber(data float64) *Number {
	return &Number{data}
}

// Create a new string with the provided string data.
func (ctx *Context) NewString(data string) *String {
	return &String{data}
}

// Create a new string using [fmt.Printf]-style formatting.
func (ctx *Context) NewStringf(format string, args ...any) *String {
	return &String{fmt.Sprintf(format, args...)}
}

// Create a new regexp with the provided RE2 regular expression pattern.
//
// Produces an error if pattern is not a valid RE2 regular expression.
func (ctx *Context) NewRegexp(pattern string) (*Regexp, error) {
	data, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regular expression \"%s\"", escape(pattern))
	}
	return &Regexp{data}, nil
}

// Create a new regexp with the provided RE2 regular expression pattern.
//
// Panics if pattern is not a valid RE2 regular expression.
func (ctx *Context) NewRegexpOrPanic(pattern string) *Regexp {
	result, err := ctx.NewRegexp(pattern)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new empty vector.
func (ctx *Context) NewEmptyVector() *Vector {
	return &Vector{data: nil}
}

// Create a new vector containing the provided elements. Providing a nil or
// zero-length elements slice will produce the empty vector.
//
// Produces an error if elements contains a value that cannot be stored in a
// vector.
//
// Elements passed to [Context.NewVector] must be un-owned values, and
// ownership of the underlying elements slice is transferred into
// [Context.NewVector].
func (ctx *Context) NewVector(elements []Value) (*Vector, error) {
	result := &Vector{data: nil}
	for _, element := range elements {
		if err := result.Push(element); err != nil {
			return nil, fmt.Errorf("invalid vector construction with element %v", element)
		}
	}
	return result, nil
}

// Create a new vector containing the provided elements. Providing a nil or
// zero-length elements slice will produce the empty vector.
//
// Panics if elements contains a value that cannot be stored in a vector.
//
// Elements passed to [Context.NewVectorOrPanic] must be un-owned values, and
// ownership of the underlying elements slice is transferred into
// [Context.NewVectorOrPanic].
func (ctx *Context) NewVectorOrPanic(elements []Value) *Vector {
	result, err := ctx.NewVector(elements)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new empty map.
func (ctx *Context) NewEmptyMap() *Map {
	return &Map{
		data: nil,
		meta: ctx.mapMeta,
		name: nil,
	}
}

// Create a new map containing the provided key-value pairs in insertion order.
// Providing a nil or zero-length elements slice will produce the empty map.
//
// Produces an error if elements contains a key or value that cannot be stored
// in a map.
//
// Key-value pairs passed to [Context.NewMap] must contain un-owned keys and
// values, and ownership of the underlying elements slice is transferred into
// [Context.NewMap].
func (ctx *Context) NewMap(elements []MapPair) (*Map, error) {
	if elements == nil || len(elements) == 0 {
		return &Map{
			data: nil,
			meta: ctx.mapMeta,
			name: nil,
		}, nil
	}

	result := &Map{
		data: nil,
		meta: ctx.mapMeta,
		name: nil,
	}
	for _, element := range elements {
		err := result.Insert(element.Key, element.Value)
		if err != nil {
			return nil, fmt.Errorf("invalid map construction with key %v and value %v", element.Key, element.Value)
		}
	}
	return result, nil
}

// Create a new map containing the provided key-value pairs in insertion order.
// Providing a nil or zero-length elements slice will produce the empty map.
//
// Panics if elements contains a key or value that cannot be stored in a map.
//
// Key-value pairs passed to [Context.NewMapOrPanic] must contain un-owned keys
// and values, and ownership of the underlying elements slice is transferred
// into [Context.NewMapOrPanic].
func (ctx *Context) NewMapOrPanic(elements []MapPair) *Map {
	result, err := ctx.NewMap(elements)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new map containing the provided key-value pairs in insertion order,
// and with a metamap of the provided type. Providing a nil or zero-length
// elements slice will produce the empty map.
//
// Produces an error if elements contains a key or value that cannot be stored
// in a map, or if meta is not a metamap.
//
// Key-value pairs passed to [Context.NewMapWithType] must contain un-owned
// keys and values, and ownership of the underlying elements slice is
// transferred into [Context.NewMapWithType].
func (ctx *Context) NewMapWithType(meta *Map, elements []MapPair) (*Map, error) {
	if meta.name == nil {
		return nil, errors.New("meta argument is not a metamap")
	}

	result, err := ctx.NewMap(elements)
	if err != nil {
		return nil, err
	}
	result.meta = meta.Copy().(*Map)

	return result, nil
}

// Create a new map containing the provided key-value pairs in insertion order,
// and with a metamap of the provided type. Providing a nil or zero-length
// elements slice will produce the empty map.
//
// Panics if elements contains a key or value that cannot be stored in a map,
// or if meta is not a metamap.
//
// Key-value pairs passed to [Context.NewMapWithTypeOrPanic] must contain
// un-owned keys and values, and ownership of the underlying elements slice is
// transferred into [Context.NewMapWithTypeOrPanic].
func (ctx *Context) NewMapWithTypeOrPanic(meta *Map, elements []MapPair) *Map {
	result, err := ctx.NewMapWithType(meta, elements)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new metamap containing the provided key-value pairs in insertion
// order, and with the provided name. Providing a nil or zero-length elements
// slice will produce the empty metamap.
//
// Produces an error if elements contains a key or value that cannot be stored
// in a map.
//
// Key-value pairs passed to [Context.NewMetaMap] must contain un-owned keys
// and values, and ownership of the underlying elements slice is transferred
// into [Context.NewMetaMap].
func (ctx *Context) NewMetaMap(name string, elements []MapPair) (*Map, error) {
	result, err := ctx.NewMap(elements)
	if err != nil {
		return nil, err
	}
	result.name = &name
	return result.Freeze().(*Map), nil
}

// Create a new metamap containing the provided key-value pairs in insertion
// order, and with the provided name. Providing a nil or zero-length elements
// slice will produce the empty metamap.
//
// Panics if elements contains a key or value that cannot be stored in a map.
//
// Key-value pairs passed to [Context.NewMetaMapOrPanic] must contain un-owned
// keys and values, and ownership of the underlying elements slice is
// transferred into [Context.NewMetaMapOrPanic].
func (ctx *Context) NewMetaMapOrPanic(name string, elements []MapPair) *Map {
	result, err := ctx.NewMetaMap(name, elements)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new empty set.
func (ctx *Context) NewEmptySet() *Set {
	return &Set{data: nil}
}

// Create a new set containing the provided elements in insertion order.
// Providing a nil or zero-length elements slice will produce the empty set.
//
// Produces an error if elements contains a value that cannot be stored in a
// set.
//
// Elements passed to [Context.NewSet] must be un-owned values, and ownership
// of the underlying elements slice is transferred into [Context.NewSet].
func (ctx *Context) NewSet(elements []Value) (*Set, error) {
	if elements == nil || len(elements) == 0 {
		return &Set{data: nil}, nil
	}

	result := &Set{data: nil}
	for _, element := range elements {
		err := result.Insert(element)
		if err != nil {
			return nil, fmt.Errorf("invalid set construction with element %v", element)
		}
	}
	return result, nil
}

// Create a new set containing the provided elements in insertion order.
// Providing a nil or zero-length elements slice will produce the empty set.
//
// Panics if elements contains a value that cannot be stored in a set.
//
// Elements passed to [Context.NewSetOrPanic] must be un-owned values, and
// ownership of the underlying elements slice is transferred into
// [Context.NewSetOrPanic].
func (ctx *Context) NewSetOrPanic(elements []Value) *Set {
	result, err := ctx.NewSet(elements)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new reference to the provided value.
func (ctx *Context) newReference(value Value) *Reference {
	value.CopyOnWrite()
	markReferenced(value)
	return &Reference{value}
}

// Create a new source-defined function from the provided AST node with the
// provided environment.
func (ctx *Context) newFunction(ast *AstExpressionFunction, env *Environment) *Function {
	return &Function{ast, env}
}

// Create a new built-in function with the provided name, expected argument
// types, and provided implementation function.
func (ctx *Context) NewBuiltin(name string, types []Type, impl func(*Context, []Value) (Value, error)) *Builtin {
	return &Builtin{name, types, impl, false}
}

// Create a new built-in function with the provided name, expected argument
// types, and provided implementation function.
//
// Takes an implicit `self` argument by reference. This `self` argument must
// not escape, as the Mellifera runtime treats the self reference as temporary.
func (ctx *Context) NewBuiltinWithSelfByReference(name string, types []Type, impl func(*Context, []Value) (Value, error)) *Builtin {
	return &Builtin{name, types, impl, true}
}

// Create a new opaque external value.
//
// Produces an error if the provided data is not a pointer.
func (ctx *Context) NewExternal(data any) (*External, error) {
	if reflect.ValueOf(data).Kind() != reflect.Pointer {
		return nil, fmt.Errorf("invalid external data (expected pointer, received %T)", data)
	}

	return &External{data, nil}, nil
}

// Create a new opaque external value.
//
// Panics if the provided data is not a pointer.
func (ctx *Context) NewExternalOrPanic(data any) *External {
	result, err := ctx.NewExternal(data)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new opaque external value with the provided metamap.
//
// Produces an error if the provided data is not a pointer, or if meta is not a
// metamap.
func (ctx *Context) NewExternalWithType(meta *Map, data any) (*External, error) {
	if meta.name == nil {
		return nil, errors.New("meta argument is not a metamap")
	}

	result, err := ctx.NewExternal(data)
	if err != nil {
		return nil, err
	}
	result.meta = meta

	return result, nil
}

// Create a new opaque external value with the provided metamap.
//
// Panics if the provided data is not a pointer, or if meta is not a metamap.
func (ctx *Context) NewExternalWithTypeOrPanic(meta *Map, data any) *External {
	result, err := ctx.NewExternalWithType(meta, data)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// Create a new value from the provided Mellifera source code, executed within
// a child environment of the base environment.
//
// Produces an error if evaluation of the provided source code fails.
func (ctx *Context) NewValueFromSource(name string, source string) (Value, error) {
	var location *SourceLocation = nil
	if name != "" {
		location = &SourceLocation{fmt.Sprintf("%s@builtin", name), 1}
	}

	lexer := NewLexer(ctx, source, location)
	parser, err := NewParser(&lexer)
	if err != nil {
		return nil, err
	}
	program, err := parser.ParseProgram()
	if err != nil {
		return nil, err
	}
	env := NewEnvironment(ctx.BaseEnvironment)
	return program.Eval(ctx, env)
}

// Create a new value from the provided Mellifera source code, executed within
// a child environment of the base environment.
//
// Panics if evaluation of the provided source code fails.
func (ctx *Context) NewValueFromSourceOrPanic(name string, source string) Value {
	value, err := ctx.NewValueFromSource(name, source)
	if err != nil {
		panic(err.Error())
	}
	return value
}

func (ctx *Context) GetModule(path string) (Value, bool) {
	cached, ok := ctx.importFileCache[path]
	if !ok {
		return nil, false
	}
	return cached.Copy(), true
}

func (ctx *Context) SetModule(path string, value Value) {
	ctx.importFileCache[path] = value.Copy()
}

type Null struct {
}

func (self *Null) Typename() string {
	return "null"
}

func (self *Null) String() string {
	return "null"
}

func (self *Null) Meta(ctx *Context) *Map {
	return nil
}

func (self *Null) Take() Value {
	return self // immutable value
}

func (self *Null) Copy() Value {
	return self // immutable value
}

func (self *Null) CopyOnWrite() {
	// immutable value
}

func (self *Null) Freeze() Value {
	return self // immutable value
}

func (self *Null) IsImmutable() bool {
	return true
}

func (self *Null) Hash() uint64 {
	return 0
}

func (self *Null) Equal(other Value) bool {
	_, ok := other.(*Null)
	return ok
}

func (self *Null) CombEncode(e *CombEncoder) error {
	return e.writeString(self.String())
}

type Boolean struct {
	data bool
}

func (self *Boolean) Data() bool {
	return self.data
}

func (self *Boolean) Typename() string {
	return "boolean"
}

func (self *Boolean) String() string {
	if self.data {
		return "true"
	}
	return "false"
}

func (self *Boolean) Meta(ctx *Context) *Map {
	return ctx.booleanMeta
}

func (self *Boolean) Take() Value {
	return self // immutable value
}

func (self *Boolean) Copy() Value {
	return self // immutable value
}

func (self *Boolean) CopyOnWrite() {
	// immutable value
}

func (self *Boolean) Freeze() Value {
	return self // immutable value
}

func (self *Boolean) IsImmutable() bool {
	return true
}

func (self *Boolean) Hash() uint64 {
	if self.data {
		return 1
	}
	return 0
}

func (self *Boolean) Equal(other Value) bool {
	othr, ok := other.(*Boolean)
	if !ok {
		return false
	}
	return self.data == othr.data
}

func (self *Boolean) CombEncode(e *CombEncoder) error {
	return e.writeString(self.String())
}

type Number struct {
	data float64
}

func (self *Number) Data() float64 {
	return self.data
}

func (self *Number) Typename() string {
	return "number"
}

func (self *Number) String() string {
	if math.IsNaN(self.data) {
		return "NaN"
	}
	if self.data == math.Inf(+1) {
		return "Inf"
	}
	if self.data == math.Inf(-1) {
		return "-Inf"
	}
	if self.data == 0 {
		// Special case for IEEE-754 +0 and -0, which are distinct in their bit
		// representation, but should always be stringified as "0".
		return "0"
	}
	if math.Trunc(self.data) == self.data {
		return strconv.FormatFloat(self.data, 'f', 0, 64)
	}
	return strconv.FormatFloat(self.data, 'f', -1, 64)
}

func (self *Number) Meta(ctx *Context) *Map {
	return ctx.numberMeta
}

func (self *Number) Take() Value {
	return self // immutable value
}

func (self *Number) Copy() Value {
	return self // immutable value
}

func (self *Number) CopyOnWrite() {
	// immutable value
}

func (self *Number) Freeze() Value {
	return self // immutable value
}

func (self *Number) IsImmutable() bool {
	return true
}

func (self *Number) Hash() uint64 {
	if self.data == 0 {
		// Special case for IEEE-754 +0 and -0, which are distinct in their bit
		// representation, but should compare equal as map keys.
		return 0
	}
	if math.IsNaN(self.data) {
		// Special case for IEEE-754 NaN, which can have many possible bit
		// representations, all of which should compare equal as map keys.
		return 1
	}
	return fmix64(math.Float64bits(self.data))
}

func (self *Number) Equal(other Value) bool {
	othr, ok := other.(*Number)
	if !ok {
		return false
	}
	if math.IsNaN(self.data) && math.IsNaN(othr.data) {
		// Special case for IEEE-754 NaN, which can have many possible bit
		// representations, all of which should compare equal as map keys.
		return true
	}
	return self.data == othr.data
}

func (self *Number) CombEncode(e *CombEncoder) error {
	if e.err == nil && (math.IsInf(self.data, 0) || math.IsNaN(self.data)) {
		e.err = fmt.Errorf("invalid comb value %v", self)
		return e.err
	}
	return e.writeString(self.String())
}

type String struct {
	data string
}

func (self *String) Data() string {
	return self.data
}

func (self *String) Typename() string {
	return "string"
}

func (self *String) String() string {
	return fmt.Sprintf("\"%s\"", escape(self.data))
}

func (self *String) Meta(ctx *Context) *Map {
	return ctx.stringMeta
}

func (self *String) Take() Value {
	return self // immutable value
}

func (self *String) Copy() Value {
	return self // immutable value
}

func (self *String) CopyOnWrite() {
	// immutable value
}

func (self *String) Freeze() Value {
	return self // immutable value
}

func (self *String) IsImmutable() bool {
	return true
}

func (self *String) Hash() uint64 {
	return fnv1a(self.data)
}

func (self *String) Equal(other Value) bool {
	othr, ok := other.(*String)
	if !ok {
		return false
	}
	return self.data == othr.data
}

func (self *String) CombEncode(e *CombEncoder) error {
	return e.writeString(self.String())
}

type Regexp struct {
	data *regexp.Regexp
}

func (self *Regexp) Data() *regexp.Regexp {
	return self.data
}

func (self *Regexp) Typename() string {
	return "regexp"
}

func (self *Regexp) String() string {
	return fmt.Sprintf("r\"%s\"", escape(self.data.String()))
}

func (self *Regexp) Meta(ctx *Context) *Map {
	return ctx.regexpMeta
}

func (self *Regexp) Take() Value {
	return self // immutable value
}

func (self *Regexp) Copy() Value {
	return self // immutable value
}

func (self *Regexp) CopyOnWrite() {
	// immutable value
}

func (self *Regexp) Freeze() Value {
	return self // immutable value
}

func (self *Regexp) IsImmutable() bool {
	return true
}

func (self *Regexp) Hash() uint64 {
	return fnv1a(self.data.String())
}

func (self *Regexp) Equal(other Value) bool {
	othr, ok := other.(*Regexp)
	if !ok {
		return false
	}
	return self.data.String() == othr.data.String()
}

func (self *Regexp) CombEncode(e *CombEncoder) error {
	if e.err == nil {
		e.err = fmt.Errorf("invalid comb value %v", self)
	}
	return e.err
}

type containerState int

const (
	// The container is currently free to be taken and owned by another entity.
	containerStateFree = iota
	// The container is currently owned and must be given before it can be
	// owned by another entity.
	containerStateOwned
	// The container is frozen and immutable, so giving or taking it will have
	// no effect.
	containerStateFrozen
)

type vectorData struct {
	elements []Value
	uses     int
	refs     int
}

type Vector struct {
	data  *vectorData
	state containerState
}

func (self *Vector) Typename() string {
	return "vector"
}

func (self *Vector) String() string {
	if self.data == nil || len(self.data.elements) == 0 {
		return "[]"
	}

	s := make([]string, len(self.data.elements))
	for i, element := range self.data.elements {
		s[i] = element.String()
	}
	return fmt.Sprintf("[%s]", strings.Join(s, ", "))
}

func (self *Vector) Meta(ctx *Context) *Map {
	return ctx.vectorMeta
}

func (self *Vector) Take() Value {
	switch self.state {
	case containerStateFree:
		// free -> owned
		self.state = containerStateOwned
	case containerStateOwned:
		panic("attempting to take owned vector")
	case containerStateFrozen:
		// immutable value
	default:
		panic("unreachable")
	}
	return self
}

func (self *Vector) Copy() Value {
	if self.IsImmutable() {
		return self // immutable value
	}

	if self.data == nil {
		return &Vector{data: nil}
	}

	if self.data.refs > 0 {
		// Deep-copy elements to ensure that shared data containing at least
		// one reference does not allow for shared mutation of semantically
		// separate values created via copy.
		elements := make([]Value, len(self.data.elements))
		for i, element := range self.data.elements {
			elements[i] = element.Copy().Take()
		}
		return &Vector{
			data: &vectorData{
				elements: elements,
				uses:     1,
			},
		}
	}

	self.data.uses += 1
	return &Vector{data: self.data}
}

func (self *Vector) CopyOnWrite() {
	if self.data != nil && self.data.uses > 1 {
		self.data.uses -= 1
		elements := make([]Value, len(self.data.elements))
		for i, element := range self.data.elements {
			elements[i] = element.Copy().Take()
		}
		self.data = &vectorData{
			elements: elements,
			uses:     1,
		}
	}
}

func (self *Vector) Freeze() Value {
	if self.IsImmutable() {
		return self
	}

	value := self.Copy().(*Vector)
	value.CopyOnWrite()
	if value.data != nil {
		for i := range value.data.elements {
			value.data.elements[i] = value.data.elements[i].Freeze()
		}
	}
	value.state = containerStateFrozen
	return value
}

func (self *Vector) IsImmutable() bool {
	return self.state == containerStateFrozen
}

func (self *Vector) Hash() uint64 {
	var hash uint64 = 0
	if self.data != nil {
		for _, element := range self.data.elements {
			hash += element.Hash()
		}
	}
	return hash
}

func (self *Vector) Equal(other Value) bool {
	othr, ok := other.(*Vector)
	if !ok {
		return false
	}

	if self.Count() != othr.Count() {
		// ["foo", "bar", "baz"] != ["foo", "bar"]
		return false
	}
	if self.Count() == 0 {
		// [] == []
		return true
	}

	if self.data == othr.data {
		// Non-empty vectors with the same backing data are structurally equal.
		//
		// let x = ["foo", "bar", "baz"];
		// let y = x; # x and y share backing data
		return true
	}

	// Non-empty vectors with separate backing data.
	for i := range self.data.elements {
		if !self.data.elements[i].Equal(othr.data.elements[i]) {
			return false
		}
	}

	return true
}

func (self *Vector) CombEncode(e *CombEncoder) error {
	if self.data == nil || len(self.data.elements) == 0 {
		_ = e.writeString("[]")
		return e.err
	}

	_ = e.writeString("[")
	if e.Indent != nil {
		_ = e.writeEndOfLine()
	}
	e.indentLevel += 1

	for i, element := range self.data.elements {
		_ = e.writeIndent("")
		_ = element.CombEncode(e)

		if i != len(self.data.elements)-1 {
			_ = e.writeString(",")
			_ = e.writeEndOfLine()
		} else if e.Indent != nil {
			_ = e.writeEndOfLine()
		}
	}

	e.indentLevel -= 1
	_ = e.writeIndent("]")

	return e.err
}

func (self *Vector) Count() int {
	if self.data == nil {
		return 0
	}

	return len(self.data.elements)
}

func (self *Vector) elements() []Value {
	if self.data == nil {
		return []Value{}
	}

	return self.data.elements
}

func (self *Vector) Elements() []Value {
	if self.data == nil {
		return []Value{}
	}

	elements := make([]Value, len(self.data.elements))
	copy(elements, self.data.elements)
	return elements
}

func (self *Vector) Get(index int) Value {
	return self.data.elements[index]
}

func (self *Vector) Set(index int, value Value) error {
	if self.IsImmutable() {
		return fmt.Errorf("attempted to modify immutable vector %v", self)
	}

	if valueReference, ok := value.(*Reference); ok {
		return fmt.Errorf("attempted vector element assignment with element type reference to %v", valueReference.data.Typename())
	}

	self.CopyOnWrite()
	self.data.elements[index] = value.Take()
	return nil
}

func (self *Vector) Insert(index int, value Value) error {
	if self.IsImmutable() {
		return fmt.Errorf("attempted to modify immutable vector %v", self)
	}

	if valueReference, ok := value.(*Reference); ok {
		return fmt.Errorf("attempted vector element insert with element type reference to %v", valueReference.data.Typename())
	}

	if self.Count() >= MAX_INDEX_INTEGER {
		return fmt.Errorf("result vector exceeds maximum count of %v", MAX_INDEX_INTEGER)
	}

	self.CopyOnWrite()

	if self.data == nil {
		self.data = &vectorData{
			elements: nil,
			uses:     1,
		}
	}

	self.data.elements = slices.Insert(self.data.elements, index, value.Take())
	return nil
}

func (self *Vector) Remove(index int) (Value, error) {
	if self.IsImmutable() {
		return nil, fmt.Errorf("attempted to modify immutable vector %v", self)
	}

	self.CopyOnWrite()
	if self.data == nil || len(self.data.elements) == 0 {
		return nil, fmt.Errorf("attempted to remove from an empty vector")
	}

	element := self.data.elements[index]
	self.data.elements = slices.Delete(self.data.elements, index, index+1)
	return element.Copy(), nil
}

func (self *Vector) Push(value Value) error {
	if self.IsImmutable() {
		return fmt.Errorf("attempted to modify immutable vector %v", self)
	}

	if valueReference, ok := value.(*Reference); ok {
		return fmt.Errorf("attempted vector element push with element type reference to %v", valueReference.data.Typename())
	}

	if self.Count() >= MAX_INDEX_INTEGER {
		return fmt.Errorf("result vector exceeds maximum count of %v", MAX_INDEX_INTEGER)
	}

	self.CopyOnWrite()
	if self.data == nil {
		self.data = &vectorData{
			elements: nil,
			uses:     1,
		}
	}
	self.data.elements = append(self.data.elements, value.Take())
	return nil
}

// Returns nil when popping from an empty vector.
func (self *Vector) Pop() (Value, error) {
	if self.IsImmutable() {
		return nil, fmt.Errorf("attempted to modify immutable vector %v", self)
	}

	self.CopyOnWrite()
	if self.data == nil || len(self.data.elements) == 0 {
		return nil, nil
	}

	element := self.data.elements[len(self.data.elements)-1]
	self.data.elements = self.data.elements[:len(self.data.elements)-1]
	return element.Copy(), nil
}

type MapPair struct {
	Key   Value
	Value Value
}

const (
	orderedHashMapSmallCap = 8
	orderedHashMapSlotFree = -1
	orderedHashMapSlotDead = -2
)

type orderedHashMapSmallEntry struct {
	hash  uint64
	key   Value
	value Value
}

type orderedHashMapLargeEntry struct {
	hash  uint64
	key   Value
	value Value
	dead  bool
}

type orderedHashMap struct {
	// Small Mode: Entries inline within small[:live] in insertion order.
	// Large Mode: Backing array small[:] is zeroed.
	small [orderedHashMapSmallCap]orderedHashMapSmallEntry
	// Small Mode: Nil slice.
	// Large Mode: Non-nil slice (including dead entries) in insertion order.
	large []orderedHashMapLargeEntry
	// Open-addressing index with len(index) as a power of two, where elements
	// are entry indices that are in the free, live, or dead state.
	index []int32
	live  int // Count of live entries.
	dead  int // Count of dead entries (large mode only).
	used  int // Count of non-free index slots (large mode only).
}

func (self *orderedHashMap) count() int {
	return self.live
}

// SMALL MODE ONLY
// Returns the index of the provided key with the provided hash in the small
// entry buffer. Returns -1 if no entry is found.
func (self *orderedHashMap) findSmall(key Value, hash uint64) int {
	for i := 0; i < self.live; i += 1 {
		if self.small[i].hash == hash && self.small[i].key.Equal(key) {
			return i
		}
	}
	return -1
}

// LARGE MODE ONLY
// Returns the index of the provided key with the provided hash in the large
// entry buffer. Returns -1 if no entry is found.
func (self *orderedHashMap) findLarge(key Value, hash uint64) int {
	mask := uint64(len(self.index) - 1)
	i := hash & mask
	for {
		slot := self.index[i]
		if slot == orderedHashMapSlotFree {
			return -1
		}
		if slot >= 0 {
			e := &self.large[slot]
			if e.hash == hash && e.key.Equal(key) {
				return int(slot)
			}
		}
		i = (i + 1) & mask
	}
}

func (self *orderedHashMap) lookup(key Value) (Value, bool) {
	hash := key.Hash()
	if self.large == nil {
		if i := self.findSmall(key, hash); i != -1 {
			return self.small[i].value, true
		}
		return nil, false
	}
	if i := self.findLarge(key, hash); i != -1 {
		return self.large[i].value, true
	}
	return nil, false
}

func (self *orderedHashMap) lookupEntry(key Value) (Value, Value, bool) {
	hash := key.Hash()
	if self.large == nil {
		if i := self.findSmall(key, hash); i != -1 {
			return self.small[i].key, self.small[i].value, true
		}
	} else if i := self.findLarge(key, hash); i != -1 {
		return self.large[i].key, self.large[i].value, true
	}
	return nil, nil, false
}

func (self *orderedHashMap) insert(key, value Value) {
	hash := key.Hash()

	// Replace an existing entry if it already exists in the map.
	if self.large == nil {
		if i := self.findSmall(key, hash); i != -1 {
			self.small[i].key = key
			self.small[i].value = value
			return
		}
	} else if i := self.findLarge(key, hash); i != -1 {
		self.large[i].key = key
		self.large[i].value = value
		return
	}

	if self.large == nil {
		if self.live < orderedHashMapSmallCap {
			self.small[self.live] = orderedHashMapSmallEntry{
				hash:  hash,
				key:   key,
				value: value,
			}
			self.live += 1
			return
		}

		// Not enough storage in the small buffer. Transform from small mode to
		// large mode by migrating inline entries into a heap-allocated slice.
		self.large = make([]orderedHashMapLargeEntry, self.live, 2*orderedHashMapSmallCap)
		for i := 0; i < self.live; i += 1 {
			self.large[i] = orderedHashMapLargeEntry{
				hash:  self.small[i].hash,
				key:   self.small[i].key,
				value: self.small[i].value,
			}
		}
		// Clear memory of previously used small entries.
		self.small = [orderedHashMapSmallCap]orderedHashMapSmallEntry{}

		// Build initial index.
		self.index = make([]int32, 4*orderedHashMapSmallCap)
		for i := range self.index {
			self.index[i] = orderedHashMapSlotFree
		}
		mask := uint64(len(self.index) - 1)
		for n := range self.large {
			i := self.large[n].hash & mask
			for self.index[i] != orderedHashMapSlotFree {
				i = (i + 1) & mask
			}
			self.index[i] = int32(n)
		}
		self.used = self.live
	}

	// Rebuild threshold sits at a 3/4 load factor somewhat arbitrarily.
	if (self.used+1)*4 > len(self.index)*3 {
		self.rebuild()
	}

	// Probe for a free or dead slot in the index.
	mask := uint64(len(self.index) - 1)
	i := hash & mask
	for {
		slot := self.index[i]
		if slot == orderedHashMapSlotFree {
			self.used += 1
			break
		}
		if slot == orderedHashMapSlotDead {
			break
		}
		i = (i + 1) & mask
	}

	self.large = append(self.large, orderedHashMapLargeEntry{
		hash:  hash,
		key:   key,
		value: value,
	})
	self.index[i] = int32(len(self.large) - 1)
	self.live += 1
}

func (self *orderedHashMap) rebuild() {
	out := 0
	for i := range self.large {
		if self.large[i].dead {
			continue
		}
		if out != i {
			self.large[out] = self.large[i]
		}
		out += 1
	}
	clear(self.large[out:])
	self.large = self.large[:out]
	self.dead = 0

	capacity := 4 * orderedHashMapSmallCap
	// Keep load at or below a 3/8 load factor, chosen somewhat arbitrarily.
	for capacity*3 < (self.live+1)*8 {
		capacity *= 2
	}
	if capacity == len(self.index) {
		for i := range self.index {
			self.index[i] = orderedHashMapSlotFree
		}
	} else {
		self.index = make([]int32, capacity)
		for i := range self.index {
			self.index[i] = orderedHashMapSlotFree
		}
	}

	mask := uint64(len(self.index) - 1)
	for n := range self.large {
		i := self.large[n].hash & mask
		for self.index[i] != orderedHashMapSlotFree {
			i = (i + 1) & mask
		}
		self.index[i] = int32(n)
	}
	self.used = out
}

func (self *orderedHashMap) remove(key Value) {
	hash := key.Hash()
	if self.large == nil {
		i := self.findSmall(key, hash)
		if i == -1 {
			return
		}
		copy(self.small[i:self.live-1], self.small[i+1:self.live])
		// Clear memory of previously used small entry.
		self.small[self.live-1] = orderedHashMapSmallEntry{}
		self.live -= 1
		return
	}

	mask := uint64(len(self.index) - 1)
	i := hash & mask
	for {
		slot := self.index[i]
		if slot == orderedHashMapSlotFree {
			return
		}
		if slot >= 0 {
			e := &self.large[slot]
			if e.hash == hash && e.key.Equal(key) {
				self.index[i] = orderedHashMapSlotDead
				// Clear memory of previous entry, while setting a tombstone.
				*e = orderedHashMapLargeEntry{dead: true}
				self.live -= 1
				self.dead += 1
				// Keep iteration O(live) in the case of many removals.
				if self.dead > self.live {
					self.rebuild()
				}
				return
			}
		}
		i = (i + 1) & mask
	}
}

// Iterate over key-value pairs in insertion order.
// The receiver ordered hash map must not be modified during iteration.
func (self *orderedHashMap) entries() iter.Seq2[Value, Value] {
	return func(yield func(Value, Value) bool) {
		if self.large == nil {
			for i := 0; i < self.live; i += 1 {
				if !yield(self.small[i].key, self.small[i].value) {
					return
				}
			}
			return
		}
		for i := range self.large {
			e := &self.large[i]
			if e.dead {
				continue
			}
			if !yield(e.key, e.value) {
				return
			}
		}
	}
}

// Iterate over keys in insertion order.
// The receiver ordered hash map must not be modified during iteration.
func (self *orderedHashMap) keys() iter.Seq[Value] {
	return func(yield func(Value) bool) {
		for k := range self.entries() {
			if !yield(k) {
				return
			}
		}
	}
}

// Iterate over values in insertion order.
// The receiver ordered hash map must not be modified during iteration.
func (self *orderedHashMap) values() iter.Seq[Value] {
	return func(yield func(Value) bool) {
		for _, v := range self.entries() {
			if !yield(v) {
				return
			}
		}
	}
}

type mapData struct {
	hmap orderedHashMap
	uses int
	refs int
}

type Map struct {
	data  *mapData
	meta  *Map    // Optional
	name  *string // Optional (non-nil implies that this is a frozen metamap)
	state containerState
}

func (self *Map) Typename() string {
	if self.meta != nil && self.meta.name != nil {
		// Instance of a custom type that has its own name.
		return *self.meta.name
	}
	return "map"
}

func (self *Map) String() string {
	if self.data == nil || self.data.hmap.count() == 0 {
		return "Map{}"
	}

	s := make([]string, 0)
	for key, value := range self.data.hmap.entries() {
		s = append(s, fmt.Sprintf("%v: %v", key, value))
	}
	return fmt.Sprintf("{%s}", strings.Join(s, ", "))
}

func (self *Map) Meta(ctx *Context) *Map {
	return self.meta
}

func (self *Map) Take() Value {
	switch self.state {
	case containerStateFree:
		// free -> owned
		self.state = containerStateOwned
	case containerStateOwned:
		panic("attempting to take owned map")
	case containerStateFrozen:
		// immutable value
	default:
		panic("unreachable")
	}
	return self
}

func (self *Map) Copy() Value {
	if self.IsImmutable() {
		return self // immutable value
	}

	if self.data == nil {
		return &Map{
			data: nil,
			meta: self.meta,
			name: self.name,
		}
	}

	if self.data.refs > 0 {
		// Deep-copy elements to ensure that shared data containing at least
		// one reference does not allow for shared mutation of semantically
		// separate values created via copy.
		data := &mapData{uses: 1}
		for key, value := range self.data.hmap.entries() {
			data.hmap.insert(key.Copy().Take(), value.Copy().Take())
		}
		return &Map{
			data: data,
			meta: self.meta,
			name: self.name,
		}
	}

	self.data.uses += 1
	return &Map{
		data: self.data,
		meta: self.meta,
		name: self.name,
	}
}

func (self *Map) CopyOnWrite() {
	if self.data != nil && self.data.uses > 1 {
		self.data.uses -= 1
		data := &mapData{
			uses: 1,
		}

		for key, value := range self.data.hmap.entries() {
			data.hmap.insert(key.Copy().Take(), value.Copy().Take())
		}
		self.data = data
	}
}

func (self *Map) Freeze() Value {
	if self.IsImmutable() {
		return self
	}

	value := self.Copy().(*Map)
	value.CopyOnWrite()
	if value.data != nil {
		pairs := value.Pairs()
		for _, pair := range pairs {
			err := value.Insert(pair.Key.Freeze(), pair.Value.Freeze())
			if err != nil {
				panic(err) // should never occur
			}
		}
	}
	value.state = containerStateFrozen
	return value
}

func (self *Map) IsImmutable() bool {
	return self.state == containerStateFrozen
}

func (self *Map) Hash() uint64 {
	var hash uint64 = 0
	if self.data != nil {
		for key, value := range self.data.hmap.entries() {
			hash += key.Hash() + value.Hash()
		}
	}
	return hash
}

func (self *Map) Equal(other Value) bool {
	othr, ok := other.(*Map)
	if !ok {
		return false
	}

	if self.Count() != othr.Count() {
		// {"foo": 123, "bar": 456} != {"foo": 123}
		return false
	}
	if self.Count() == 0 {
		// Map{} == Map{}
		return true
	}

	if self.data == othr.data {
		// Non-empty maps with the same backing data are structurally equal.
		//
		// let x = {"foo": 123, "bar": 456};
		// let y = x; # x and y share backing data
		return true
	}

	for key, value := range self.data.hmap.entries() {
		// Non-empty maps with separate backing data.
		othrValue, ok := othr.Lookup(key)
		if !ok {
			return false
		}
		if !value.Equal(othrValue) {
			return false
		}
	}

	return true
}

func (self *Map) CombEncode(e *CombEncoder) error {
	if self.data == nil || self.data.hmap.count() == 0 {
		_ = e.writeString("Map{}")
		return e.err
	}

	_ = e.writeString("{")
	if e.Indent != nil {
		_ = e.writeEndOfLine()
	}
	e.indentLevel += 1

	remaining := self.data.hmap.count()
	for key, value := range self.data.hmap.entries() {
		_ = e.writeIndent("")
		_ = key.CombEncode(e)
		_ = e.writeString(":")
		_ = e.writeString(e.Separator)
		_ = value.CombEncode(e)

		remaining -= 1
		if remaining != 0 {
			_ = e.writeString(",")
			_ = e.writeEndOfLine()
		} else if e.Indent != nil {
			_ = e.writeEndOfLine()
		}
	}

	e.indentLevel -= 1
	_ = e.writeIndent("}")

	return e.err
}

func (self *Map) Count() int {
	if self.data == nil {
		return 0
	}

	return self.data.hmap.count()
}

func (self *Map) Pairs() []MapPair {
	if self.data == nil {
		return []MapPair{}
	}

	pairs := make([]MapPair, 0, self.data.hmap.count())
	for key, value := range self.data.hmap.entries() {
		pairs = append(pairs, MapPair{key, value})
	}
	return pairs
}

// Returns nil on lookup failure.
func (self *Map) Get(key Value) Value {
	lookup, _ := self.Lookup(key)
	return lookup
}

func (self *Map) Lookup(key Value) (Value, bool) {
	if self.data == nil {
		return nil, false
	}

	return self.data.hmap.lookup(key)
}

func (self *Map) Insert(key, value Value) error {
	if self.IsImmutable() {
		return fmt.Errorf("attempted to modify immutable map %v", self)
	}

	if keyReference, ok := key.(*Reference); ok {
		return fmt.Errorf("attempted map insert with key type reference to %v", keyReference.data.Typename())
	}

	if valueReference, ok := value.(*Reference); ok {
		return fmt.Errorf("attempted map insert with value type reference to %v", valueReference.data.Typename())
	}

	if self.Count() >= MAX_INDEX_INTEGER && self.Get(key) == nil {
		return fmt.Errorf("result map exceeds maximum count of %v", MAX_INDEX_INTEGER)
	}

	self.CopyOnWrite()
	if self.data == nil {
		self.data = &mapData{
			uses: 1,
		}
	}

	self.data.hmap.insert(key.Take(), value.Take())
	return nil
}

func (self *Map) Remove(key Value) error {
	if self.IsImmutable() {
		return fmt.Errorf("attempted to modify immutable map %v", self)
	}

	if keyReference, ok := key.(*Reference); ok {
		return fmt.Errorf("attempted map remove with key type reference to %v", keyReference.data.Typename())
	}

	if self.data == nil {
		return nil
	}

	self.CopyOnWrite()
	self.data.hmap.remove(key)
	return nil
}

type setData struct {
	hmap orderedHashMap // Entries of the form {key, nil}.
	uses int
	refs int
}

type Set struct {
	data  *setData
	state containerState
}

func (self *Set) Typename() string {
	return "set"
}

func (self *Set) String() string {
	if self.data == nil || self.data.hmap.count() == 0 {
		return "Set{}"
	}

	s := make([]string, 0)
	for element := range self.data.hmap.keys() {
		s = append(s, element.String())
	}
	return fmt.Sprintf("{%s}", strings.Join(s, ", "))
}

func (self *Set) Meta(ctx *Context) *Map {
	return ctx.setMeta
}

func (self *Set) Take() Value {
	switch self.state {
	case containerStateFree:
		// free -> owned
		self.state = containerStateOwned
	case containerStateOwned:
		panic("attempting to take owned set")
	case containerStateFrozen:
		// immutable value
	default:
		panic("unreachable")
	}
	return self
}

func (self *Set) Copy() Value {
	if self.IsImmutable() {
		return self // immutable value
	}

	if self.data == nil {
		return &Set{data: nil}
	}

	if self.data.refs > 0 {
		// Deep-copy elements to ensure that shared data containing at least
		// one reference does not allow for shared mutation of semantically
		// separate values created via copy.
		data := &setData{uses: 1}
		for element := range self.data.hmap.keys() {
			data.hmap.insert(element.Copy().Take(), nil)
		}
		return &Set{data: data}
	}

	self.data.uses += 1
	return &Set{data: self.data}
}

func (self *Set) CopyOnWrite() {
	if self.data != nil && self.data.uses > 1 {
		self.data.uses -= 1
		data := &setData{
			uses: 1,
		}

		for element := range self.data.hmap.keys() {
			data.hmap.insert(element.Copy().Take(), nil)
		}
		self.data = data
	}
}

func (self *Set) Freeze() Value {
	if self.IsImmutable() {
		return self
	}

	value := self.Copy().(*Set)
	value.CopyOnWrite()
	if value.data != nil {
		for _, element := range value.Elements() {
			err := value.Insert(element.Freeze())
			if err != nil {
				panic(err) // should never occur
			}
		}
	}
	value.state = containerStateFrozen
	return value
}

func (self *Set) IsImmutable() bool {
	return self.state == containerStateFrozen
}

func (self *Set) Hash() uint64 {
	var hash uint64 = 0
	if self.data != nil {
		for element := range self.data.hmap.keys() {
			hash += element.Hash()
		}
	}
	return hash
}

func (self *Set) Equal(other Value) bool {
	othr, ok := other.(*Set)
	if !ok {
		return false
	}

	if self.Count() != othr.Count() {
		// {"foo", "bar", "baz"} != {"foo", "bar"}
		return false
	}
	if self.Count() == 0 {
		// Set{} == Set{}
		return true
	}

	if self.data == othr.data {
		// Non-empty sets with the same backing data are structurally equal.
		//
		// let x = {"foo", "bar", "baz"};
		// let y = x; # x and y share backing data
		return true
	}

	for element := range self.data.hmap.keys() {
		// Non-empty sets with separate backing data.
		if _, ok := othr.Lookup(element); !ok {
			return false
		}
	}

	return true
}

func (self *Set) CombEncode(e *CombEncoder) error {
	if self.data == nil || self.data.hmap.count() == 0 {
		_ = e.writeString("Set{}")
		return e.err
	}

	_ = e.writeString("{")
	if e.Indent != nil {
		_ = e.writeEndOfLine()
	}
	e.indentLevel += 1

	remaining := self.data.hmap.count()
	for element := range self.data.hmap.keys() {
		_ = e.writeIndent("")
		_ = element.CombEncode(e)

		remaining -= 1
		if remaining != 0 {
			_ = e.writeString(",")
			_ = e.writeEndOfLine()
		} else if e.Indent != nil {
			_ = e.writeEndOfLine()
		}
	}

	e.indentLevel -= 1
	_ = e.writeIndent("}")

	return e.err
}

func (self *Set) Count() int {
	if self.data == nil {
		return 0
	}

	return self.data.hmap.count()
}

func (self *Set) Elements() []Value {
	if self.data == nil {
		return []Value{}
	}

	elements := make([]Value, 0, self.data.hmap.count())
	for element := range self.data.hmap.keys() {
		elements = append(elements, element)
	}
	return elements
}

// Returns nil on lookup failure.
func (self *Set) Get(value Value) Value {
	lookup, _ := self.Lookup(value)
	return lookup
}

func (self *Set) Lookup(value Value) (Value, bool) {
	if self.data == nil {
		return nil, false
	}

	element, _, ok := self.data.hmap.lookupEntry(value)
	if !ok {
		return nil, false
	}

	return element, true
}

func (self *Set) Insert(value Value) error {
	if self.IsImmutable() {
		return fmt.Errorf("attempted to modify immutable set %v", self)
	}

	if valueReference, ok := value.(*Reference); ok {
		return fmt.Errorf("attempted set insert with element type reference to %v", valueReference.data.Typename())
	}

	if self.Count() >= MAX_INDEX_INTEGER && self.Get(value) == nil {
		return fmt.Errorf("result set exceeds maximum count of %v", MAX_INDEX_INTEGER)
	}

	self.CopyOnWrite()
	if self.data == nil {
		self.data = &setData{
			uses: 1,
		}
	}

	self.data.hmap.insert(value.Take(), nil)
	return nil
}

func (self *Set) Remove(value Value) error {
	if self.IsImmutable() {
		return fmt.Errorf("attempted to modify immutable set %v", self)
	}

	if valueReference, ok := value.(*Reference); ok {
		return fmt.Errorf("attempted set remove with element type reference to %v", valueReference.data.Typename())
	}

	if self.data == nil {
		return nil
	}

	self.CopyOnWrite()
	self.data.hmap.remove(value)
	return nil
}

type Reference struct {
	data Value
}

func (self *Reference) Data() Value {
	return self.data
}

func (self *Reference) Typename() string {
	return "reference"
}

func (self *Reference) String() string {
	return fmt.Sprintf("reference@%p", self.data)
}

func (self *Reference) Meta(ctx *Context) *Map {
	return ctx.referenceMeta
}

func (self *Reference) Take() Value {
	return self // immutable value
}

func (self *Reference) Copy() Value {
	return self // immutable value
}

func (self *Reference) CopyOnWrite() {
	// immutable value
}

func (self *Reference) Freeze() Value {
	return self // immutable value
}

func (self *Reference) IsImmutable() bool {
	return true
}

func (self *Reference) Hash() uint64 {
	return fmix64(uint64(reflect.ValueOf(self.data).Pointer()))
}

func (self *Reference) Equal(other Value) bool {
	othr, ok := other.(*Reference)
	if !ok {
		return false
	}
	return reflect.ValueOf(self.data).Pointer() == reflect.ValueOf(othr.data).Pointer()
}

func (self *Reference) CombEncode(e *CombEncoder) error {
	if e.err == nil {
		e.err = fmt.Errorf("invalid comb value %v", self)
	}
	return e.err
}

type Function struct {
	ast *AstExpressionFunction
	env *Environment
}

func (self *Function) Typename() string {
	return "function"
}

func (self *Function) String() string {
	name := "function"
	if self.ast.Name != nil {
		name = self.ast.Name.data
	}
	for _, r := range name {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
			name = escape(name)
			break
		}
	}
	if self.ast.Location != nil {
		return fmt.Sprintf("%s@[%v, line %v]", name, self.ast.Location.File, self.ast.Location.Line)
	}
	return name
}

func (self *Function) Meta(ctx *Context) *Map {
	return ctx.functionMeta
}

func (self *Function) Take() Value {
	return self // immutable value
}

func (self *Function) Copy() Value {
	return self // immutable value
}

func (self *Function) CopyOnWrite() {
	// immutable value
}

func (self *Function) Freeze() Value {
	return self // immutable value
}

func (self *Function) IsImmutable() bool {
	return true
}

func (self *Function) Hash() uint64 {
	return fmix64(uint64(reflect.ValueOf(self.ast).Pointer() + reflect.ValueOf(self.env).Pointer()))
}

func (self *Function) Equal(other Value) bool {
	othr, ok := other.(*Function)
	if !ok {
		return false
	}
	return reflect.ValueOf(self.ast).Pointer() == reflect.ValueOf(othr.ast).Pointer() && reflect.ValueOf(self.env).Pointer() == reflect.ValueOf(othr.env).Pointer()
}

func (self *Function) CombEncode(e *CombEncoder) error {
	if e.err == nil {
		e.err = fmt.Errorf("invalid comb value %v", self)
	}
	return e.err
}

type Builtin struct {
	name  string
	types []Type
	impl  func(*Context, []Value) (Value, error)
	byRef bool
}

func (self *Builtin) Typename() string {
	return "function"
}

func (self *Builtin) String() string {
	return fmt.Sprintf("%s@builtin", self.name)
}

func (self *Builtin) Meta(ctx *Context) *Map {
	return ctx.functionMeta
}

func (self *Builtin) Take() Value {
	return self // immutable value
}

func (self *Builtin) Copy() Value {
	return self // immutable value
}

func (self *Builtin) CopyOnWrite() {
	// immutable value
}

func (self *Builtin) Freeze() Value {
	return self // immutable value
}

func (self *Builtin) IsImmutable() bool {
	return true
}

func (self *Builtin) Hash() uint64 {
	return fnv1a(self.name)
}

func (self *Builtin) Equal(other Value) bool {
	othr, ok := other.(*Builtin)
	if !ok {
		return false
	}
	return self.name == othr.name && reflect.ValueOf(self.impl).Pointer() == reflect.ValueOf(othr.impl).Pointer()
}

func (self *Builtin) CombEncode(e *CombEncoder) error {
	if e.err == nil {
		e.err = fmt.Errorf("invalid comb value %v", self)
	}
	return e.err
}

type External struct {
	data any
	meta *Map // Optional
}

func (self *External) Data() any {
	return self.data
}

func (self *External) Typename() string {
	if self.meta != nil && self.meta.name != nil {
		// Instance of a custom type that has its own name.
		return *self.meta.name
	}
	return "external"
}

func (self *External) String() string {
	return fmt.Sprintf("external(%v)", self.data)
}

func (self *External) Meta(ctx *Context) *Map {
	return self.meta
}

func (self *External) Take() Value {
	return self // immutable value
}

func (self *External) Copy() Value {
	return self // immutable value
}

func (self *External) CopyOnWrite() {
	// immutable value
}

func (self *External) Freeze() Value {
	return self // immutable value
}

func (self *External) IsImmutable() bool {
	return true
}

func (self *External) Hash() uint64 {
	return fmix64(uint64(reflect.ValueOf(self.data).Pointer()))
}

func (self *External) Equal(other Value) bool {
	othr, ok := other.(*External)
	if !ok {
		return false
	}
	return self.data == othr.data
}

func (self *External) CombEncode(e *CombEncoder) error {
	if e.err == nil {
		e.err = fmt.Errorf("invalid comb value %v", self)
	}
	return e.err
}

type SourceLocation struct {
	File string
	Line int
}

func optionalSourceLocationIntoValue(ctx *Context, location *SourceLocation) Value {
	if location == nil {
		return ctx.Null
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("file"), ctx.NewString(location.File)},
		{ctx.NewString("line"), ctx.NewNumber(float64(location.Line))},
	})
}

type ParseError struct {
	Location *SourceLocation // Optional
	why      string
}

func (self ParseError) Error() string {
	return self.why
}

// Token Kinds
const (
	// Meta
	TOKEN_EOF = "end-of-file"
	// Identifiers and Literals
	TOKEN_IDENTIFIER   = "identifier"
	TOKEN_TEMPLATE     = "template"
	TOKEN_NUMBER       = "number"
	TOKEN_STRING       = "string"
	TOKEN_REGEXP       = "regexp"
	TOKEN_REGEXP_GROUP = "regexp group"
	// Operators
	TOKEN_ADD    = "+"
	TOKEN_SUB    = "-"
	TOKEN_MUL    = "*"
	TOKEN_DIV    = "/"
	TOKEN_REM    = "%"
	TOKEN_EQ     = "=="
	TOKEN_NE     = "!="
	TOKEN_LE     = "<="
	TOKEN_GE     = ">="
	TOKEN_LT     = "<"
	TOKEN_GT     = ">"
	TOKEN_EQ_RE  = "=~"
	TOKEN_NE_RE  = "!~"
	TOKEN_MKREF  = ".&"
	TOKEN_DEREF  = ".*"
	TOKEN_DOT    = "."
	TOKEN_SCOPE  = "::"
	TOKEN_ASSIGN = "="
	// Delimiters
	TOKEN_COMMA     = ","
	TOKEN_COLON     = ":"
	TOKEN_SEMICOLON = ";"
	TOKEN_LPAREN    = "("
	TOKEN_RPAREN    = ")"
	TOKEN_LBRACE    = "{"
	TOKEN_RBRACE    = "}"
	TOKEN_LBRACKET  = "["
	TOKEN_RBRACKET  = "]"
	// Keywords
	TOKEN_TYPE     = "type"
	TOKEN_EXTENDS  = "extends"
	TOKEN_NULL     = "null"
	TOKEN_TRUE     = "true"
	TOKEN_FALSE    = "false"
	TOKEN_MAP      = "Map"
	TOKEN_SET      = "Set"
	TOKEN_FUNCTION = "function"
	TOKEN_NEW      = "new"
	TOKEN_NOT      = "not"
	TOKEN_AND      = "and"
	TOKEN_OR       = "or"
	TOKEN_LET      = "let"
	TOKEN_IF       = "if"
	TOKEN_ELIF     = "elif"
	TOKEN_ELSE     = "else"
	TOKEN_FOR      = "for"
	TOKEN_IN       = "in"
	TOKEN_WHILE    = "while"
	TOKEN_BREAK    = "break"
	TOKEN_CONTINUE = "continue"
	TOKEN_TRY      = "try"
	TOKEN_CATCH    = "catch"
	TOKEN_ERROR    = "error"
	TOKEN_RETURN   = "return"
	TOKEN_FREEZE   = "freeze"
)

type Token struct {
	Kind     string
	Literal  string
	Location *SourceLocation // Optional
	// Optional data component of the token for tokens which require
	// passing such data through to the parser and/or evaluator.
	//
	// Holds a Value for types that can be constructed at lex time.
	// Holds a []AstExpression for template components.
	// Holds an int for group capture number.
	data any
}

func (self Token) String() string {
	if self.Literal != "" {
		return self.Literal
	}
	return self.Kind
}

func (self Token) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(self.Kind)},
		{ctx.NewString("literal"), ctx.NewString(self.Literal)},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
	})
}

type Lexer struct {
	ctx      *Context
	source   string
	location *SourceLocation // Optional
	position int

	keywords map[string]string
}

func NewLexer(ctx *Context, source string, location *SourceLocation) Lexer {
	keywords := map[string]string{
		TOKEN_NULL:     TOKEN_NULL,
		TOKEN_TRUE:     TOKEN_TRUE,
		TOKEN_FALSE:    TOKEN_FALSE,
		TOKEN_MAP:      TOKEN_MAP,
		TOKEN_SET:      TOKEN_SET,
		TOKEN_FUNCTION: TOKEN_FUNCTION,
		TOKEN_TYPE:     TOKEN_TYPE,
		TOKEN_EXTENDS:  TOKEN_EXTENDS,
		TOKEN_NEW:      TOKEN_NEW,
		TOKEN_NOT:      TOKEN_NOT,
		TOKEN_AND:      TOKEN_AND,
		TOKEN_OR:       TOKEN_OR,
		TOKEN_LET:      TOKEN_LET,
		TOKEN_IF:       TOKEN_IF,
		TOKEN_ELIF:     TOKEN_ELIF,
		TOKEN_ELSE:     TOKEN_ELSE,
		TOKEN_FOR:      TOKEN_FOR,
		TOKEN_IN:       TOKEN_IN,
		TOKEN_WHILE:    TOKEN_WHILE,
		TOKEN_BREAK:    TOKEN_BREAK,
		TOKEN_CONTINUE: TOKEN_CONTINUE,
		TOKEN_TRY:      TOKEN_TRY,
		TOKEN_CATCH:    TOKEN_CATCH,
		TOKEN_ERROR:    TOKEN_ERROR,
		TOKEN_RETURN:   TOKEN_RETURN,
		TOKEN_FREEZE:   TOKEN_FREEZE,
	}

	return Lexer{
		ctx:      ctx,
		source:   source,
		location: location,
		position: 0,

		keywords: keywords,
	}
}

func (self *Lexer) currentLocation() *SourceLocation {
	if self.location == nil {
		return nil
	}
	return &SourceLocation{self.location.File, self.location.Line}
}

func (self *Lexer) currentRune() rune {
	if self.position >= len(self.source) {
		return rune(0)
	}
	current, _ := utf8.DecodeRuneInString(self.source[self.position:])
	return current
}

func (self *Lexer) peekRune() rune {
	if self.position+1 >= len(self.source) {
		return rune(0)
	}
	_, currentSize := utf8.DecodeRuneInString(self.source[self.position:])
	peek, _ := utf8.DecodeRuneInString(self.source[self.position+currentSize:])
	return peek
}

func (self *Lexer) isEof() bool {
	return self.position >= len(self.source)
}

func (self *Lexer) remaining() string {
	return self.source[self.position:]
}

func (self *Lexer) advanceRune() {
	if self.isEof() {
		return
	}
	if self.location != nil && self.currentRune() == '\n' {
		self.location.Line += 1
	}
	_, size := utf8.DecodeRuneInString(self.source[self.position:])
	self.position += size
}

func (self *Lexer) expectRune(r rune) error {
	if self.isEof() {
		return ParseError{
			Location: self.currentLocation(),
			why:      fmt.Sprintf("expected %s, found end-of-file", quote(string([]rune{r}))),
		}
	}
	current := self.currentRune()
	if current != r {
		return ParseError{
			Location: self.currentLocation(),
			why:      fmt.Sprintf("expected %s, found %s", quote(string([]rune{r})), quote(string([]rune{current}))),
		}
	}
	self.advanceRune()
	return nil
}

func (self *Lexer) skipWhitespace() {
	for !self.isEof() && unicode.IsSpace(self.currentRune()) {
		self.advanceRune()
	}
}

func (self *Lexer) skipComment() {
	if self.currentRune() != '#' {
		return
	}
	for !self.isEof() && self.currentRune() != '\n' {
		self.advanceRune()
	}
	self.advanceRune()
}

func (self *Lexer) skipWhiteSpaceAndComments() {
	for !self.isEof() && (unicode.IsSpace(self.currentRune()) || self.currentRune() == '#') {
		self.skipWhitespace()
		self.skipComment()
	}
}

func (self *Lexer) lexKeywordOrIdentifier() (Token, error) {
	if !(unicode.IsLetter(self.currentRune()) || self.currentRune() == '_') {
		return Token{}, errors.New("empty keyword or identifier")
	}
	literal := ""
	for unicode.IsLetter(self.currentRune()) || unicode.IsNumber(self.currentRune()) || self.currentRune() == '_' {
		literal += string(self.currentRune())
		self.advanceRune()
	}

	keyword, ok := self.keywords[literal]
	if ok {
		return Token{
			Kind:     keyword,
			Literal:  literal,
			Location: self.currentLocation(),
		}, nil
	}
	return Token{
		Kind:     TOKEN_IDENTIFIER,
		Literal:  literal,
		Location: self.currentLocation(),
	}, nil
}

func (self *Lexer) lexNumber() (Token, error) {
	bin := reIntegerBin.FindString(self.source[self.position:])
	if bin != "" {
		self.position += len(bin)
		parsed, err := strconv.ParseInt(bin, 0, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return Token{}, ParseError{
					Location: self.currentLocation(),
					why:      fmt.Sprintf("binary integer %s is outside the safe integer range", bin),
				}
			}
			return Token{}, err
		}
		if parsed < MIN_SAFE_INTEGER || parsed > MAX_SAFE_INTEGER {
			return Token{}, ParseError{
				Location: self.currentLocation(),
				why:      fmt.Sprintf("binary integer %s is outside the safe integer range", bin),
			}
		}
		return Token{
			Kind:     TOKEN_NUMBER,
			Literal:  bin,
			Location: self.currentLocation(),
			data:     self.ctx.NewNumber(float64(parsed)),
		}, nil
	}

	oct := reIntegerOct.FindString(self.source[self.position:])
	if oct != "" {
		self.position += len(oct)
		parsed, err := strconv.ParseInt(oct, 0, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return Token{}, ParseError{
					Location: self.currentLocation(),
					why:      fmt.Sprintf("octal integer %s is outside the safe integer range", oct),
				}
			}
			return Token{}, err
		}
		if parsed < MIN_SAFE_INTEGER || parsed > MAX_SAFE_INTEGER {
			return Token{}, ParseError{
				Location: self.currentLocation(),
				why:      fmt.Sprintf("octal integer %s is outside the safe integer range", oct),
			}
		}
		return Token{
			Kind:     TOKEN_NUMBER,
			Literal:  oct,
			Location: self.currentLocation(),
			data:     self.ctx.NewNumber(float64(parsed)),
		}, nil
	}

	hex := reIntegerHex.FindString(self.source[self.position:])
	if hex != "" {
		self.position += len(hex)
		parsed, err := strconv.ParseInt(hex, 0, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return Token{}, ParseError{
					Location: self.currentLocation(),
					why:      fmt.Sprintf("hexadecimal integer %s is outside the safe integer range", hex),
				}
			}
			return Token{}, err
		}
		if parsed < MIN_SAFE_INTEGER || parsed > MAX_SAFE_INTEGER {
			return Token{}, ParseError{
				Location: self.currentLocation(),
				why:      fmt.Sprintf("hexadecimal integer %s is outside the safe integer range", hex),
			}
		}
		return Token{
			Kind:     TOKEN_NUMBER,
			Literal:  hex,
			Location: self.currentLocation(),
			data:     self.ctx.NewNumber(float64(parsed)),
		}, nil
	}

	dec := reNumberDec.FindString(self.source[self.position:])
	if dec != "" {
		self.position += len(dec)
		parsed, err := strconv.ParseFloat(dec, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				// From https://pkg.go.dev/strconv#ParseFloat:
				//
				// > If s is syntactically well-formed but is more than 1/2 ULP
				// > away from the largest floating point number of the given
				// > size, ParseFloat returns f = ±Inf, err.Err = ErrRange.
				//
				// Mellifera chooses to accept this parsing as ±Inf without
				// error.
				return Token{
					Kind:     TOKEN_NUMBER,
					Literal:  dec,
					Location: self.currentLocation(),
					data:     self.ctx.NewNumber(parsed),
				}, nil
			}
			return Token{}, err
		}
		return Token{
			Kind:     TOKEN_NUMBER,
			Literal:  dec,
			Location: self.currentLocation(),
			data:     self.ctx.NewNumber(parsed),
		}, nil
	}

	return Token{}, errors.New("invalid number")
}

func (self *Lexer) lexEscStringPart() ([]byte, error) {
	if self.isEof() {
		return nil, ParseError{
			Location: self.currentLocation(),
			why:      "expected character, found end-of-file",
		}
	}

	if self.currentRune() == '\n' {
		return nil, ParseError{
			Location: self.currentLocation(),
			why:      "expected character, found newline",
		}
	}

	if !unicode.IsPrint(self.currentRune()) {
		return nil, ParseError{
			Location: self.currentLocation(),
			why:      fmt.Sprintf("expected printable character, found %#x", self.currentRune()),
		}
	}

	if self.currentRune() == '\\' && self.peekRune() == 't' {
		self.advanceRune()
		self.advanceRune()
		return []byte("\t"), nil
	}

	if self.currentRune() == '\\' && self.peekRune() == 'n' {
		self.advanceRune()
		self.advanceRune()
		return []byte("\n"), nil
	}

	if self.currentRune() == '\\' && self.peekRune() == '"' {
		self.advanceRune()
		self.advanceRune()
		return []byte("\""), nil
	}

	if self.currentRune() == '\\' && self.peekRune() == '\\' {
		self.advanceRune()
		self.advanceRune()
		return []byte("\\"), nil
	}

	if self.currentRune() == '\\' && self.peekRune() == 'x' {
		self.advanceRune()
		self.advanceRune()
		nybbles := []rune{self.currentRune(), self.peekRune()}
		self.advanceRune()
		self.advanceRune()
		mapping := map[rune]int{
			'0': 0x0,
			'1': 0x1,
			'2': 0x2,
			'3': 0x3,
			'4': 0x4,
			'5': 0x5,
			'6': 0x6,
			'7': 0x7,
			'8': 0x8,
			'9': 0x9,
			'A': 0xA,
			'B': 0xB,
			'C': 0xC,
			'D': 0xD,
			'E': 0xE,
			'F': 0xF,
			'a': 0xA,
			'b': 0xB,
			'c': 0xC,
			'd': 0xD,
			'e': 0xE,
			'f': 0xF,
		}
		nybble0, foundNybble0 := mapping[nybbles[0]]
		nybble1, foundNybble1 := mapping[nybbles[1]]
		if !(foundNybble0 && foundNybble1) {
			sequence := "\\x" + string(nybbles)
			return nil, ParseError{
				Location: self.currentLocation(),
				why:      fmt.Sprintf("expected hexadecimal escape sequence, found %s", quote(sequence)),
			}
		}
		return []byte{byte(nybble0<<4 | nybble1)}, nil
	}

	if self.currentRune() == '\\' {
		sequence := string([]rune{self.currentRune(), self.peekRune()})
		return nil, ParseError{
			Location: self.currentLocation(),
			why:      fmt.Sprintf("expected escape sequence, found %s", quote(escape(sequence))),
		}
	}

	character := self.currentRune()
	self.advanceRune()
	return []byte(string(character)), nil
}

func (self *Lexer) lexEscString() (Token, error) {
	start := self.position
	if err := self.expectRune('"'); err != nil {
		return Token{}, err
	}
	bytes := []byte{}
	for !self.isEof() && self.currentRune() != '"' {
		part, err := self.lexEscStringPart()
		if err != nil {
			return Token{}, err
		}
		bytes = append(bytes, part...)
	}
	if err := self.expectRune('"'); err != nil {
		return Token{}, err
	}
	literal := self.source[start:self.position]
	return Token{
		Kind:     TOKEN_STRING,
		Literal:  literal,
		Location: self.currentLocation(),
		data:     self.ctx.NewString(string(bytes)),
	}, nil
}

func (self *Lexer) lexRawStringPart() ([]byte, error) {
	if self.isEof() {
		return []byte{}, ParseError{
			Location: self.currentLocation(),
			why:      "expected character, found end-of-file",
		}
	}

	character := self.currentRune()
	self.advanceRune()
	return []byte(string(character)), nil
}

func (self *Lexer) lexRawString() (Token, error) {
	location := self.currentLocation()
	start := self.position
	bytes := []byte{}
	var literal string
	if strings.HasPrefix(self.remaining(), "```") {
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		for !self.isEof() && !strings.HasPrefix(self.remaining(), "```") {
			part, err := self.lexRawStringPart()
			if err != nil {
				return Token{}, err
			}
			bytes = append(bytes, part...)
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		literal = self.source[start+3 : self.position-3]
		// Future-proof in case I want to add variable-number-of-tick raw
		// string literals in the future.
		if len(bytes) == 0 {
			return Token{}, ParseError{
				Location: location,
				why:      "invalid empty multi-tick raw string",
			}
		}
	} else {
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		for !self.isEof() && self.currentRune() != '`' {
			part, err := self.lexRawStringPart()
			if err != nil {
				return Token{}, err
			}
			bytes = append(bytes, part...)
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		literal = self.source[start:self.position]
	}
	return Token{
		Kind:     TOKEN_STRING,
		Literal:  literal,
		Location: location,
		data:     self.ctx.NewString(string(bytes)),
	}, nil
}

func (self *Lexer) lexTemplate() (Token, error) {
	location := self.currentLocation()
	start := self.position
	if err := self.expectRune('$'); err != nil {
		return Token{}, err
	}

	template := []AstExpression{}
	bytes := []byte{} // current text being parsed

	lexTemplateElement := func(defaultFunc func() ([]byte, error)) error {
		if strings.HasPrefix(self.remaining(), "{{") {
			bytes = append(bytes, []byte("{")...)
			self.position += len("{{")
			return nil
		}

		if strings.HasPrefix(self.remaining(), "}}") {
			bytes = append(bytes, []byte("}")...)
			self.position += len("}}")
			return nil
		}

		if strings.HasPrefix(self.remaining(), "{") {
			if len(bytes) != 0 {
				template = append(template, &AstExpressionString{location, self.ctx.NewString(string(bytes))})
			}
			bytes = []byte{}
			self.position += len("{")

			lexer := NewLexer(self.ctx, self.remaining(), self.currentLocation())
			parser, err := NewParser(&lexer)
			if err != nil {
				return err
			}
			expression, err := parser.ParseExpression()
			if err != nil {
				return ParseError{
					Location: location,
					why:      err.Error(),
				}
			}
			template = append(template, expression)

			if parser.currentToken.Kind != TOKEN_RBRACE {
				return ParseError{
					Location: location,
					why:      fmt.Sprintf("expected `}` to close template expression, found %s", quote(parser.currentToken.Kind)),
				}
			}
			// After parsing a template, manually advance through each rune of
			// the template so that the multi-line templates properly update
			// the current line number.
			end := len(self.source) - len(lexer.remaining())
			for self.position < end {
				self.advanceRune()
			}

			return nil
		}

		text, err := defaultFunc()
		if err != nil {
			return err
		}
		bytes = append(bytes, text...)
		return nil
	}

	if strings.HasPrefix(self.remaining(), "```") {
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		for !self.isEof() && !strings.HasPrefix(self.remaining(), "```") {
			err := lexTemplateElement(func() ([]byte, error) {
				return self.lexRawStringPart()
			})
			if err != nil {
				return Token{}, err
			}
		}
		if len(bytes) != 0 {
			template = append(template, &AstExpressionString{location, self.ctx.NewString(string(bytes))})
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
	} else if strings.HasPrefix(self.remaining(), "`") {
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		for !self.isEof() && self.currentRune() != '`' {
			err := lexTemplateElement(func() ([]byte, error) {
				return self.lexRawStringPart()
			})
			if err != nil {
				return Token{}, err
			}
		}
		if len(bytes) != 0 {
			template = append(template, &AstExpressionString{location, self.ctx.NewString(string(bytes))})
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
	} else if self.currentRune() == '"' {
		if err := self.expectRune('"'); err != nil {
			return Token{}, err
		}
		for self.currentRune() != '"' {
			err := lexTemplateElement(func() ([]byte, error) {
				return self.lexEscStringPart()
			})
			if err != nil {
				return Token{}, err
			}
		}
		if len(bytes) != 0 {
			template = append(template, &AstExpressionString{location, self.ctx.NewString(string(bytes))})
		}
		if err := self.expectRune('"'); err != nil {
			return Token{}, err
		}
	} else {
		return Token{}, ParseError{
			Location: location,
			why:      fmt.Sprintf("expected template of the form $\"...\", $`...` or $```...```, found `$` followed by %s", quote(string(self.currentRune()))),
		}
	}

	literal := self.source[start:self.position]
	return Token{
		Kind:     TOKEN_TEMPLATE,
		Literal:  literal,
		Location: location,
		data:     template,
	}, nil
}

func (self *Lexer) lexRegexp() (Token, error) {
	location := self.currentLocation()
	start := self.position
	if err := self.expectRune('r'); err != nil {
		return Token{}, err
	}

	bytes := []byte{}
	if self.currentRune() == '"' {
		if err := self.expectRune('"'); err != nil {
			return Token{}, err
		}
		for self.currentRune() != '"' {
			part, err := self.lexEscStringPart()
			if err != nil {
				return Token{}, err
			}
			bytes = append(bytes, part...)
		}
		if err := self.expectRune('"'); err != nil {
			return Token{}, err
		}
	} else if self.currentRune() == '`' {
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
		for self.currentRune() != '`' {
			part, err := self.lexRawStringPart()
			if err != nil {
				return Token{}, err
			}
			bytes = append(bytes, part...)
		}
		if err := self.expectRune('`'); err != nil {
			return Token{}, err
		}
	} else {
		return Token{}, ParseError{
			Location: location,
			why:      fmt.Sprintf("expected %s or %s, found %s", quote("\""), quote("`"), quote(string(self.currentRune()))),
		}
	}
	literal := self.source[start:self.position]
	regexp, err := self.ctx.NewRegexp(string(bytes))
	if err != nil {
		return Token{}, ParseError{
			Location: location,
			why:      err.Error(),
		}
	}
	return Token{
		Kind:     TOKEN_REGEXP,
		Literal:  literal,
		Location: location,
		data:     regexp,
	}, nil
}

func (self *Lexer) lexRegexpGroup() (Token, error) {
	location := self.currentLocation()
	start := self.position
	if err := self.expectRune('$'); err != nil {
		return Token{}, err
	}

	integer := reIntegerDec.FindString(self.source[self.position:])
	if integer != "" {
		self.position += len(integer)
		parsed, err := strconv.ParseInt(integer, 10, 0)
		if err != nil || parsed < MIN_SAFE_INTEGER || parsed > MAX_SAFE_INTEGER {
			return Token{}, ParseError{
				Location: location,
				why:      fmt.Sprintf("invalid regexp capture group $%v", integer),
			}
		}
		literal := self.source[start:self.position]
		return Token{
			Kind:     TOKEN_REGEXP_GROUP,
			Literal:  literal,
			Location: location,
			data:     int(parsed),
		}, nil
	}

	return Token{}, ParseError{
		Location: location,
		why:      "invalid regexp capture group",
	}
}

func (self *Lexer) NextToken() (Token, error) {
	self.skipWhiteSpaceAndComments()
	if self.isEof() {
		return Token{
			Kind:     TOKEN_EOF,
			Literal:  "",
			Location: self.currentLocation(),
		}, nil
	}

	location := self.currentLocation()

	// Literals, Identifiers, and Keywords
	if '0' <= self.currentRune() && self.currentRune() <= '9' {
		return self.lexNumber()
	}
	if self.currentRune() == '"' {
		return self.lexEscString()
	}
	if self.currentRune() == '`' {
		return self.lexRawString()
	}
	if strings.HasPrefix(self.remaining(), "$\"") || strings.HasPrefix(self.remaining(), "$`") {
		return self.lexTemplate()
	}
	if strings.HasPrefix(self.remaining(), "r\"") || strings.HasPrefix(self.remaining(), "r`") {
		return self.lexRegexp()
	}
	if self.currentRune() == '$' && unicode.IsNumber(self.peekRune()) {
		return self.lexRegexpGroup()
	}
	if unicode.IsLetter(self.currentRune()) || self.currentRune() == '_' {
		return self.lexKeywordOrIdentifier()
	}

	// Operators and Delimiters
	matchRemaining := func(kind string) (Token, bool) {
		if strings.HasPrefix(self.remaining(), kind) {
			literal := self.source[self.position : self.position+len(kind)]
			self.position += len(kind)
			return Token{
				Kind:     kind,
				Literal:  literal,
				Location: location,
			}, true
		}
		return Token{}, false
	}
	operatorsAndDelimiters := []string{
		// Operators
		TOKEN_ADD,
		TOKEN_SUB,
		TOKEN_MUL,
		TOKEN_DIV,
		TOKEN_REM,
		TOKEN_EQ,
		TOKEN_NE,
		TOKEN_LE,
		TOKEN_GE,
		TOKEN_LT,
		TOKEN_GT,
		TOKEN_EQ_RE,
		TOKEN_NE_RE,
		TOKEN_MKREF,
		TOKEN_DEREF,
		TOKEN_DOT,
		TOKEN_SCOPE,
		TOKEN_ASSIGN,
		// Delimiters
		TOKEN_COMMA,
		TOKEN_COLON,
		TOKEN_SEMICOLON,
		TOKEN_LPAREN,
		TOKEN_RPAREN,
		TOKEN_LBRACE,
		TOKEN_RBRACE,
		TOKEN_LBRACKET,
		TOKEN_RBRACKET,
	}
	for _, d := range operatorsAndDelimiters {
		if token, match := matchRemaining(d); match {
			return token, nil
		}
	}

	return Token{}, ParseError{
		Location: self.currentLocation(),
		why:      fmt.Sprintf("unknown token %s", quote(string([]rune{self.currentRune()}))),
	}
}

type TraceElement struct {
	Location *SourceLocation // Optional
	FuncName string
}

type Error struct {
	Location *SourceLocation // Optional
	Value    Value
	Trace    []TraceElement
}

func (self Error) Error() string {
	if s, ok := self.Value.(*String); ok {
		return s.data
	}
	return self.Value.String()
}

func NewError(location *SourceLocation, value Value) Error {
	return Error{
		Location: location,
		Value:    value,
		Trace:    []TraceElement{},
	}
}

type regexpMatch struct {
	// String data tested by the last regular expression operation (=~, !~).
	string string
	// Result of the last regular expression operation (=~, !~) returned by:
	//
	// 		rhsRegexp.data.FindStringSubmatchIndex(input)
	//
	// where the Nth capture group corresponds to the [bgnIndex, endIndex]
	// slice denoted by result[2*N:2*N+2]. A slice index pair of [-1, -1]
	// indicates the Nth capture group did not match. A nil slice indicates
	// that the last regular expression operation did not match.
	result []int
}

type envRefInfo struct {
	location *SourceLocation // Optional
	name     string
	value    Value
}

type envElement struct {
	name  string
	value Value
}

var envPool = sync.Pool{
	New: func() any {
		return &Environment{}
	},
}

const (
	envHashMapSmallCap = 8
	envHashMapSlotFree = -1
)

type Environment struct {
	store []envElement
	index []int32      // Optional (non-nil implies large mode)
	outer *Environment // Optional
	match *regexpMatch // Optional
	refs  []envRefInfo
	nref  int
	held  bool
}

func NewEnvironment(outer *Environment) *Environment {
	nref := 0
	if outer != nil {
		nref = outer.nref
	}

	self := envPool.Get().(*Environment)
	*self = Environment{
		store: self.store,
		outer: outer,
		match: nil,
		refs:  self.refs,
		nref:  nref,
	}
	return self
}

// SMALL MODE ONLY
// Returns the index of name within the store via linear scan.
// Returns -1 if name is not declared.
func (self *Environment) findSmall(name string) int {
	for i := range self.store {
		if self.store[i].name == name {
			return i
		}
	}
	return -1
}

// LARGE MODE ONLY
// Returns the index of name within the store via the open-addressing index.
// Returns -1 if name is not declared.
func (self *Environment) findLarge(name string, hash uint64) int {
	mask := uint64(len(self.index) - 1)
	i := hash & mask
	for {
		slot := self.index[i]
		if slot == envHashMapSlotFree {
			return -1
		}
		if self.store[slot].name == name {
			return int(slot)
		}
		i = (i + 1) & mask
	}
}

// Generate the hash map index with the provided power-of-two slot capacity.
func (self *Environment) indexRebuild(capacity int) {
	self.index = make([]int32, capacity)
	for i := range self.index {
		self.index[i] = envHashMapSlotFree
	}
	mask := uint64(capacity - 1)
	for i := range self.store {
		slot := fnv1a(self.store[i].name) & mask
		for self.index[slot] != envHashMapSlotFree {
			slot = (slot + 1) & mask
		}
		self.index[slot] = int32(i)
	}
}

// Update the hash map index with a mapping to the provided store index.
func (self *Environment) indexInsert(name string, storeIndex int) {
	mask := uint64(len(self.index) - 1)
	slot := fnv1a(name) & mask
	for self.index[slot] != envHashMapSlotFree {
		slot = (slot + 1) & mask
	}
	self.index[slot] = int32(storeIndex)
}

// Mark that this environment has been closed-over by at least one function
// that now holds a live path to all values in this and outer environments.
func (self *Environment) markHeld() {
	env := self
	for env != nil {
		if env.held {
			// The current environment being held implies all outer
			// environments are also held.
			break
		}
		env.held = true
		env = env.outer
	}
}

// Return this environment to the environment pool if it has not been
// closed-over by at least one function.
func (self *Environment) tryReuse() {
	if self.held {
		return
	}

	clear(self.store) // re-use store allocation
	clear(self.refs)  // re-use refs allocation
	*self = Environment{store: self.store[:0], refs: self.refs[:0]}
	envPool.Put(self)
}

func (self *Environment) Let(name string, value Value) {
	self.letWithLocation(name, value, nil)
}

func (self *Environment) letWithLocation(name string, value Value, location *SourceLocation) {
	if _, ok := value.(*Reference); ok {
		self.refs = append(self.refs, envRefInfo{location, name, value})
		self.nref += 1
	}

	index := -1
	if self.index == nil {
		index = self.findSmall(name)
	} else {
		index = self.findLarge(name, fnv1a(name))
	}
	if index != -1 {
		self.store[index].value = value.Take()
		return
	}
	self.store = append(self.store, envElement{name, value.Take()})

	if len(self.store) > envHashMapSmallCap {
		if self.index == nil {
			// Switch from small mode to large mode.
			self.indexRebuild(4 * envHashMapSmallCap)
		} else if len(self.store)*4 >= len(self.index)*3 {
			// Rebuild threshold sits at a 3/4 load factor somewhat arbitrarily.
			self.indexRebuild(2 * len(self.index))
		} else {
			self.indexInsert(name, len(self.store)-1)
		}
	}
}

func (self *Environment) Set(name string, value Value) error {
	// References *should* only ever be introduced to a lexical scope via a
	// call to Environment.letWithLocation() from within the Mellifera runtime.
	if _, ok := value.(*Reference); ok {
		return errors.New("attempted assignment with a reference value")
	}

	env := self
	for env != nil {
		index := -1
		if env.index == nil {
			index = env.findSmall(name)
		} else {
			index = env.findLarge(name, fnv1a(name))
		}
		if index != -1 {
			env.store[index].value = value.Take()
			return nil
		}
		env = env.outer
	}
	return fmt.Errorf("identifier %s is not defined", quote(name))
}

func (self *Environment) Get(name string) (Value, error) {
	env := self
	for env != nil {
		index := -1
		if env.index == nil {
			index = env.findSmall(name)
		} else {
			index = env.findLarge(name, fnv1a(name))
		}
		if index != -1 {
			return env.store[index].value, nil
		}
		env = env.outer
	}
	return nil, fmt.Errorf("identifier %s is not defined", quote(name))
}

func (self *Environment) GetOrPanic(name string) Value {
	value, err := self.Get(name)
	if err != nil {
		panic(err)
	}
	return value
}

func (self *Environment) setRegexpMatch(match regexpMatch) {
	self.match = &match
}

func (self *Environment) getRegexpMatch() (regexpMatch, bool) {
	env := self
	for env != nil {
		if env.match != nil {
			return *env.match, env.match.result != nil
		}
		env = env.outer
	}
	return regexpMatch{}, false
}

type ControlFlowKind int

const (
	ControlFlowNone ControlFlowKind = iota
	ControlFlowReturn
	ControlFlowBreak
	ControlFlowContinue
)

type ControlFlow struct {
	Kind     ControlFlowKind
	Location *SourceLocation // Optional
	Value    Value           // ControlFlowReturn only
}

// Update the name values of named functions that are children somewhere in
// this map, either direct map-level values or a descendant of another map.
func updateNamedFunctions(ctx *Context, ast *AstExpressionMap, prefix string) {
	for _, pair := range ast.Elements {
		k := pair.Key
		v := pair.Value

		kAstExpressionString, ok := k.(*AstExpressionString)
		if !ok {
			continue
		}

		if vAstExpressionFunction, ok := v.(*AstExpressionFunction); ok {
			vAstExpressionFunction.Name = ctx.NewString(prefix + kAstExpressionString.Data.data)
			continue
		}
		if vAstExpressionMap, ok := v.(*AstExpressionMap); ok {
			updateNamedFunctions(ctx, vAstExpressionMap, prefix+kAstExpressionString.Data.data+TOKEN_SCOPE)
			continue
		}
	}
}

type AstNode interface {
	IntoValue(*Context) Value
}

type AstExpression interface {
	ExpressionLocation() *SourceLocation
	IntoValue(*Context) Value
	Eval(*Context, *Environment) (Value, error)
}

type AstStatement interface {
	StatementLocation() *SourceLocation
	IntoValue(*Context) Value
	Eval(*Context, *Environment) (ControlFlow, error)
}

type AstProgram struct {
	Location   *SourceLocation // Optional
	Statements []AstStatement
}

func (self AstProgram) IntoValue(ctx *Context) Value {
	statements := ctx.NewEmptyVector()
	for _, statement := range self.Statements {
		_ = statements.Push(statement.IntoValue(ctx))
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("statements"), statements},
	})
}

func (self *AstProgram) Eval(ctx *Context, env *Environment) (Value, error) {
	var result Value = ctx.Null
	for _, statement := range self.Statements {
		if statementExpression, ok := statement.(*AstStatementExpression); ok {
			// If a top-level statement is an expression, directly evaluate
			// that expression and save the result. This allows the result of
			// the last top-level expression statement to be used as the
			// result of program execution.
			value, error := statementExpression.Expression.Eval(ctx, env)
			if error != nil {
				return nil, error
			}
			result = value
			continue
		}

		cflow, error := statement.Eval(ctx, env)
		if error != nil {
			return nil, error
		}
		if cflow.Kind == ControlFlowReturn {
			return cflow.Value, nil
		}
		if cflow.Kind == ControlFlowBreak {
			return nil, NewError(cflow.Location, ctx.NewString("attempted to break outside of a loop"))
		}
		if cflow.Kind == ControlFlowContinue {
			return nil, NewError(cflow.Location, ctx.NewString("attempted to continue outside of a loop"))
		}
	}
	return moveOrCopy(result), nil
}

type AstIdentifier struct {
	Location *SourceLocation // Optional
	Name     *String         // Cached
}

func (self AstIdentifier) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("name"), self.Name.Copy()},
	})
}

type AstExpressionIdentifier struct {
	Location *SourceLocation // Optional
	Name     *String         // Cached
}

func (self AstExpressionIdentifier) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionIdentifier) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("name"), self.Name.Copy()},
	})
}

func (self *AstExpressionIdentifier) Eval(ctx *Context, env *Environment) (Value, error) {
	value, err := env.Get(self.Name.data)
	if err != nil {
		return nil, NewError(self.Location, ctx.NewString(err.Error()))
	}
	return value, err
}

type AstExpressionTemplate struct {
	Location *SourceLocation // Optional
	Template []AstExpression
}

func (self AstExpressionTemplate) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionTemplate) IntoValue(ctx *Context) Value {
	elements := []Value{}
	for _, element := range self.Template {
		elements = append(elements, element.IntoValue(ctx))
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("template"), ctx.NewVectorOrPanic(elements)},
	})
}

func (self *AstExpressionTemplate) Eval(ctx *Context, env *Environment) (Value, error) {
	output := []byte{}
	for _, element := range self.Template {
		value, err := element.Eval(ctx, env)
		if err != nil {
			return nil, err
		}

		s, err := ctx.ValueIntoString(element.ExpressionLocation(), value)
		if err != nil {
			return nil, err
		}
		output = append(output, s.data...)
	}
	return ctx.NewString(string(output)), nil
}

type AstExpressionNull struct {
	Location *SourceLocation // Optional
}

func (self AstExpressionNull) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionNull) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
	})
}

func (self *AstExpressionNull) Eval(ctx *Context, env *Environment) (Value, error) {
	return ctx.Null.Copy(), nil
}

type AstExpressionBoolean struct {
	Location *SourceLocation // Optional
	Data     *Boolean
}

func (self AstExpressionBoolean) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionBoolean) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("data"), self.Data.Copy()},
	})
}

func (self *AstExpressionBoolean) Eval(ctx *Context, env *Environment) (Value, error) {
	return self.Data.Copy(), nil
}

type AstExpressionNumber struct {
	Location *SourceLocation // Optional
	Data     *Number
}

func (self AstExpressionNumber) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionNumber) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("data"), self.Data.Copy()},
	})
}

func (self *AstExpressionNumber) Eval(ctx *Context, env *Environment) (Value, error) {
	return self.Data.Copy(), nil
}

type AstExpressionString struct {
	Location *SourceLocation // Optional
	Data     *String
}

func (self AstExpressionString) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionString) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("data"), self.Data.Copy()},
	})
}

func (self *AstExpressionString) Eval(ctx *Context, env *Environment) (Value, error) {
	return self.Data.Copy(), nil
}

type AstExpressionRegexp struct {
	Location *SourceLocation // Optional
	Data     *Regexp
}

func (self AstExpressionRegexp) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionRegexp) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("data"), ctx.NewString(self.Data.String())},
	})
}

func (self *AstExpressionRegexp) Eval(ctx *Context, env *Environment) (Value, error) {
	return self.Data.Copy(), nil
}

type AstExpressionRegexpGroup struct {
	Location *SourceLocation // Optional
	Group    int
}

func (self AstExpressionRegexpGroup) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionRegexpGroup) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("group"), ctx.NewNumber(float64(self.Group))},
	})
}

func (self *AstExpressionRegexpGroup) Eval(ctx *Context, env *Environment) (Value, error) {
	match, ok := env.getRegexpMatch()
	if !ok {
		return nil, NewError(
			self.Location,
			ctx.NewString("regular expression did not match"),
		)
	}

	bgnIndex := (2 * self.Group)
	endIndex := (2 * self.Group) + 2
	if bgnIndex < 0 || endIndex > len(match.result) {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("out-of-bounds regular expression capture group %v", self.Group),
		)
	}

	groupBgnEnd := match.result[bgnIndex:endIndex]
	if groupBgnEnd[0] == -1 {
		return ctx.NewNull(), nil
	}

	return ctx.NewString(match.string[groupBgnEnd[0]:groupBgnEnd[1]]), nil
}

type AstExpressionVector struct {
	Location *SourceLocation // Optional
	Elements []AstExpression
}

func (self AstExpressionVector) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionVector) IntoValue(ctx *Context) Value {
	elements := []Value{}
	for _, element := range self.Elements {
		elements = append(elements, element.IntoValue(ctx))
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("elements"), ctx.NewVectorOrPanic(elements)},
	})
}

func (self *AstExpressionVector) Eval(ctx *Context, env *Environment) (Value, error) {
	elements := []Value{}
	for _, element := range self.Elements {
		value, err := element.Eval(ctx, env)
		if err != nil {
			return nil, err
		}
		elements = append(elements, moveOrCopy(value))
	}
	value, err := ctx.NewVector(elements)
	if err != nil {
		return nil, NewError(
			self.Location,
			ctx.NewString(err.Error()),
		)
	}
	return value, nil
}

type AstMapPair struct {
	Key   AstExpression
	Value AstExpression
}

type AstExpressionMap struct {
	Location *SourceLocation // Optional
	Elements []AstMapPair
}

func (self AstExpressionMap) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionMap) IntoValue(ctx *Context) Value {
	elements := []Value{}
	for _, element := range self.Elements {
		pair := ctx.NewMapOrPanic([]MapPair{
			{ctx.constStringKey.Copy(), element.Key.IntoValue(ctx)},
			{ctx.constStringValue.Copy(), element.Value.IntoValue(ctx)},
		})
		elements = append(elements, pair)
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("elements"), ctx.NewVectorOrPanic(elements)},
	})
}

func (self *AstExpressionMap) Eval(ctx *Context, env *Environment) (Value, error) {
	pairs := []MapPair{}
	for _, element := range self.Elements {
		k, err := element.Key.Eval(ctx, env)
		if err != nil {
			return nil, err
		}
		v, err := element.Value.Eval(ctx, env)
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, MapPair{moveOrCopy(k), moveOrCopy(v)})
	}
	value, err := ctx.NewMap(pairs)
	if err != nil {
		return nil, NewError(
			self.Location,
			ctx.NewString(err.Error()),
		)
	}
	return value, nil
}

type AstExpressionSet struct {
	Location *SourceLocation // Optional
	Elements []AstExpression
}

func (self AstExpressionSet) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionSet) IntoValue(ctx *Context) Value {
	elements := []Value{}
	for _, element := range self.Elements {
		elements = append(elements, element.IntoValue(ctx))
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("elements"), ctx.NewVectorOrPanic(elements)},
	})
}

func (self *AstExpressionSet) Eval(ctx *Context, env *Environment) (Value, error) {
	elements := []Value{}
	for _, element := range self.Elements {
		value, err := element.Eval(ctx, env)
		if err != nil {
			return nil, err
		}
		elements = append(elements, moveOrCopy(value))
	}
	result, err := ctx.NewSet(elements)
	if err != nil {
		return nil, NewError(
			self.Location,
			ctx.NewString(err.Error()),
		)
	}
	return result, nil

}

type AstExpressionFunction struct {
	Location        *SourceLocation // Optional
	Parameters      []*AstIdentifier
	Body            *AstBlock
	Name            *String // Optional
	SelfByReference bool
}

func (self AstExpressionFunction) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionFunction) IntoValue(ctx *Context) Value {
	parameters := ctx.NewEmptyVector()
	for _, parameter := range self.Parameters {
		_ = parameters.Push(parameter.IntoValue(ctx))
	}
	var name Value = ctx.NewNull()
	if self.Name != nil {
		name = self.Name.Copy()
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("parameters"), parameters},
		{ctx.NewString("body"), self.Body.IntoValue(ctx)},
		{ctx.NewString("name"), name},
		{ctx.NewString("self_by_reference"), ctx.NewBoolean(self.SelfByReference)},
	})
}

func (self *AstExpressionFunction) Eval(ctx *Context, env *Environment) (Value, error) {
	if env.nref > 0 {
		elements := []Value{}
		for env != nil {
			for _, info := range env.refs {
				elements = append(elements, ctx.NewMapOrPanic([]MapPair{
					{ctx.NewString("name"), ctx.NewString(info.name)},
					{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, info.location)},
				}))
			}
			env = env.outer
		}
		slices.Reverse(elements)
		return nil, NewError(
			self.Location,
			ctx.NewMapOrPanic([]MapPair{
				{ctx.NewString("message"), ctx.NewString("function closes over a reference")},
				{ctx.NewString("references"), ctx.NewVectorOrPanic(elements)},
			}),
		)
	}
	env.markHeld()
	return ctx.newFunction(self, env), nil
}

type AstExpressionFreeze struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
}

func (self AstExpressionFreeze) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionFreeze) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstExpressionFreeze) Eval(ctx *Context, env *Environment) (Value, error) {
	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	return value.Freeze(), nil
}

type AstExpressionType struct {
	Location   *SourceLocation // Optional
	Name       string
	Extends    AstExpression // Optional
	Expression AstExpression
}

func (self AstExpressionType) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionType) IntoValue(ctx *Context) Value {
	var extends Value = ctx.NewNull()
	if self.Extends != nil {
		extends = self.Extends.IntoValue(ctx)
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("name"), ctx.NewString(self.Name)},
		{ctx.NewString("extends"), extends},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstExpressionType) Eval(ctx *Context, env *Environment) (Value, error) {
	var extendsMap *Map = nil
	if self.Extends != nil {
		extends, err := self.Extends.Eval(ctx, env)
		if err != nil {
			return nil, err
		}

		var ok bool
		extendsMap, ok = extends.(*Map)
		if !(ok && extendsMap.IsImmutable() && extendsMap.name != nil) {
			return nil, NewError(
				self.Extends.ExpressionLocation(),
				ctx.NewStringf("expected map value created with the %s keyword, received %v", quote(TOKEN_TYPE), extends),
			)
		}
	}

	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	valueMap, ok := value.(*Map)
	if !ok {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("expected map-like value, received %s", value.Typename()),
		)
	}

	var result *Map = nil
	if extendsMap != nil {
		// A new map is created so that all of the key-value pairs from the
		// super-type, then all of the key-value pairs from the sub-type, can
		// be added to the resulting type in that order, preserving the order
		// of key-value pairs to make it seem as if the sub-type is layered on
		// top of the super-type with map::union.
		//
		// The super-type map is immutable, so we can directly use pairs from
		// the super-type map to construct the extended map.
		result, err = ctx.NewMap(extendsMap.Pairs())
		if err != nil {
			return nil, NewError(
				self.Location,
				ctx.NewString(err.Error()),
			)
		}
		for _, pair := range valueMap.Pairs() {
			err := result.Insert(pair.Key.Copy(), pair.Value.Copy())
			if err != nil {
				return nil, NewError(
					self.Location,
					ctx.NewString(err.Error()),
				)
			}
		}
	} else {
		// A new map is created and filled with copies of each key-value pair
		// from the evaluated map expression. Creation of a new map ensures
		// that assigning a name to the result of a type expression will not
		// overwrite the name of an already frozen map.
		result = ctx.NewEmptyMap()
		if err != nil {
			return nil, NewError(
				self.Location,
				ctx.NewString(err.Error()),
			)
		}
		for _, pair := range valueMap.Pairs() {
			err := result.Insert(pair.Key.Copy(), pair.Value.Copy())
			if err != nil {
				return nil, NewError(
					self.Location,
					ctx.NewString(err.Error()),
				)
			}
		}
	}

	result = result.Freeze().(*Map)
	result.name = &self.Name
	return result, nil
}

type AstExpressionNew struct {
	Location   *SourceLocation // Optional
	Meta       AstExpression
	Expression AstExpression
}

func (self AstExpressionNew) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionNew) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("meta"), self.Meta.IntoValue(ctx)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstExpressionNew) Eval(ctx *Context, env *Environment) (Value, error) {
	meta, err := self.Meta.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	metaMap, ok := meta.(*Map)
	if !ok {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("expected map-like value, received %s", meta.Typename()),
		)
	}

	valueMap, ok := value.(*Map)
	if !ok {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("expected map-like value, received %s", value.Typename()),
		)
	}

	if metaMap.name == nil {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("expected map-like value created with the %s expression, received regular map value %v", quote(TOKEN_TYPE), meta),
		)
	}

	// A new map is created and filled with copies of each key-value pair from
	// the evaluated map expression. Creation of a new map ensures that a new
	// expression applied to a frozen map does not silently change the existing
	// metamap of that frozen map.
	result := ctx.NewEmptyMap()
	if err != nil {
		return nil, NewError(
			self.Location,
			ctx.NewString(err.Error()),
		)
	}
	for _, pair := range valueMap.Pairs() {
		err := result.Insert(pair.Key.Copy(), pair.Value.Copy())
		if err != nil {
			return nil, NewError(
				self.Location,
				ctx.NewString(err.Error()),
			)
		}
	}
	result.meta = metaMap.Copy().(*Map)
	return result, nil
}

type AstExpressionGrouped struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
}

func (self AstExpressionGrouped) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionGrouped) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstExpressionGrouped) Eval(ctx *Context, env *Environment) (Value, error) {
	return self.Expression.Eval(ctx, env)
}

type AstExpressionPositive struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
}

func (self AstExpressionPositive) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionPositive) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstExpressionPositive) Eval(ctx *Context, env *Environment) (Value, error) {
	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if number, ok := value.(*Number); ok {
		return ctx.NewNumber(+number.data), nil
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted unary + operation with type %s", value.Typename()),
	)
}

type AstExpressionNegative struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
}

func (self AstExpressionNegative) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionNegative) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstExpressionNegative) Eval(ctx *Context, env *Environment) (Value, error) {
	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if number, ok := value.(*Number); ok {
		return ctx.NewNumber(-number.data), nil
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted unary - operation with type %s", value.Typename()),
	)
}

type AstExpressionNot struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
}

func (self AstExpressionNot) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionNot) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstExpressionNot) Eval(ctx *Context, env *Environment) (Value, error) {
	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if boolean, ok := value.(*Boolean); ok {
		return ctx.NewBoolean(!boolean.data), nil
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted unary not operation with type %s", value.Typename()),
	)
}

type AstExpressionAnd struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionAnd) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionAnd) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionAnd) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	lhsBoolean, lhsIsBoolean := lhs.(*Boolean)
	if !lhsIsBoolean {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("attempted binary and operation with left-hand-side of type %s", lhs.Typename()),
		)
	}
	if !lhsBoolean.data {
		return ctx.NewBoolean(false), nil // short circuit
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhsBoolean, rhsIsBoolean := rhs.(*Boolean)
	if !rhsIsBoolean {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("attempted binary and operation with right-hand-side of type %s", rhs.Typename()),
		)
	}
	if !rhsBoolean.data {
		return ctx.NewBoolean(false), nil
	}

	return ctx.NewBoolean(true), nil
}

type AstExpressionOr struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionOr) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionOr) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionOr) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	lhsBoolean, lhsIsBoolean := lhs.(*Boolean)
	if !lhsIsBoolean {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("attempted binary or operation with left-hand-side of type %s", lhs.Typename()),
		)
	}
	if lhsBoolean.data {
		return ctx.NewBoolean(true), nil // short circuit
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhsBoolean, rhsIsBoolean := rhs.(*Boolean)
	if !rhsIsBoolean {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("attempted binary or operation with right-hand-side of type %s", rhs.Typename()),
		)
	}
	if rhsBoolean.data {
		return ctx.NewBoolean(true), nil
	}

	return ctx.NewBoolean(false), nil
}

type AstExpressionEq struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionEq) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionEq) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionEq) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	return ctx.NewBoolean(lhs.Equal(rhs)), nil
}

type AstExpressionNe struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionNe) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionNe) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionNe) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	return ctx.NewBoolean(!lhs.Equal(rhs)), nil
}

type AstExpressionLe struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionLe) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionLe) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionLe) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewBoolean(lhsNumber.data <= rhsNumber.data || (math.IsNaN(lhsNumber.data) && math.IsNaN(rhsNumber.data))), nil
		}
	}

	if lhsString, lhsIsString := lhs.(*String); lhsIsString {
		if rhsString, rhsIsString := rhs.(*String); rhsIsString {
			return ctx.NewBoolean(lhsString.data <= rhsString.data), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted <= operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionGe struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionGe) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionGe) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionGe) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewBoolean(lhsNumber.data >= rhsNumber.data || (math.IsNaN(lhsNumber.data) && math.IsNaN(rhsNumber.data))), nil
		}
	}

	if lhsString, lhsIsString := lhs.(*String); lhsIsString {
		if rhsString, rhsIsString := rhs.(*String); rhsIsString {
			return ctx.NewBoolean(lhsString.data >= rhsString.data), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted >= operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionLt struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionLt) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionLt) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionLt) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewBoolean(lhsNumber.data < rhsNumber.data), nil
		}
	}

	if lhsString, lhsIsString := lhs.(*String); lhsIsString {
		if rhsString, rhsIsString := rhs.(*String); rhsIsString {
			return ctx.NewBoolean(lhsString.data < rhsString.data), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted < operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionGt struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionGt) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionGt) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionGt) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewBoolean(lhsNumber.data > rhsNumber.data), nil
		}
	}

	if lhsString, lhsIsString := lhs.(*String); lhsIsString {
		if rhsString, rhsIsString := rhs.(*String); rhsIsString {
			return ctx.NewBoolean(lhsString.data > rhsString.data), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted > operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionEqRe struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionEqRe) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionEqRe) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionEqRe) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsString, lhsIsString := lhs.(*String); lhsIsString {
		if rhsRegexp, rhsIsRegexp := rhs.(*Regexp); rhsIsRegexp {
			result := rhsRegexp.data.FindStringSubmatchIndex(lhsString.data)
			env.setRegexpMatch(regexpMatch{lhsString.data, result})
			return ctx.NewBoolean(result != nil), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted =~ operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionNeRe struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionNeRe) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionNeRe) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionNeRe) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsString, lhsIsString := lhs.(*String); lhsIsString {
		if rhsRegexp, rhsIsRegexp := rhs.(*Regexp); rhsIsRegexp {
			result := rhsRegexp.data.FindStringSubmatchIndex(lhsString.data)
			env.setRegexpMatch(regexpMatch{lhsString.data, result})
			return ctx.NewBoolean(result == nil), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted !~ operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionAdd struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionAdd) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionAdd) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionAdd) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewNumber(lhsNumber.data + rhsNumber.data), nil
		}
	}

	if lhsString, lhsIsString := lhs.(*String); lhsIsString {
		if rhsString, rhsIsString := rhs.(*String); rhsIsString {
			if len(lhsString.data)+len(rhsString.data) > MAX_INDEX_INTEGER {
				return nil, NewError(self.Location, ctx.NewStringf("result string exceeds maximum count of %v", MAX_INDEX_INTEGER))
			}
			return ctx.NewString(lhsString.data + rhsString.data), nil
		}
	}

	if lhsVector, lhsIsVector := lhs.(*Vector); lhsIsVector {
		if rhsVector, rhsIsVector := rhs.(*Vector); rhsIsVector {
			if lhsVector.Count()+rhsVector.Count() > MAX_INDEX_INTEGER {
				return nil, NewError(self.Location, ctx.NewStringf("result vector exceeds maximum count of %v", MAX_INDEX_INTEGER))
			}
			elements := []Value{}
			for _, element := range lhsVector.elements() {
				elements = append(elements, element.Copy())
			}
			for _, element := range rhsVector.elements() {
				elements = append(elements, element.Copy())
			}
			result, err := ctx.NewVector(elements)
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			return result, nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted + operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionSub struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionSub) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionSub) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionSub) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewNumber(lhsNumber.data - rhsNumber.data), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted - operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionMul struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionMul) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionMul) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionMul) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewNumber(lhsNumber.data * rhsNumber.data), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted * operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionDiv struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionDiv) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionDiv) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionDiv) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			return ctx.NewNumber(lhsNumber.data / rhsNumber.data), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted / operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionRem struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstExpressionRem) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionRem) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionRem) Eval(ctx *Context, env *Environment) (Value, error) {
	lhs, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	if lhsNumber, lhsIsNumber := lhs.(*Number); lhsIsNumber {
		if rhsNumber, rhsIsNumber := rhs.(*Number); rhsIsNumber {
			// The remainder will have the same sign as the dividend.
			// This behavior is identical to C's remainder operator.
			//   +7 % +3 => +1
			//   +7 % -3 => +1
			//   -7 % +3 => -1
			//   -7 % -3 => -1
			return ctx.NewNumber(math.Mod(lhsNumber.data, rhsNumber.data)), nil
		}
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted %% operation with types %s and %s", lhs.Typename(), rhs.Typename()),
	)
}

type AstExpressionAccessIndex struct {
	Location *SourceLocation // Optional
	Store    AstExpression
	Field    AstExpression
}

func (self AstExpressionAccessIndex) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionAccessIndex) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("store"), self.Store.IntoValue(ctx)},
		{ctx.NewString("field"), self.Field.IntoValue(ctx)},
	})
}

func (self *AstExpressionAccessIndex) Eval(ctx *Context, env *Environment) (Value, error) {
	store, err := self.Store.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	field, err := self.Field.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	accessVector := func(storeVector *Vector) (Value, error) {
		index, err := ValueAsIndex(field)
		if err != nil {
			return nil, NewError(
				self.Location,
				ctx.NewStringf("invalid vector access with index %v (%s)", field, err.Error()),
			)
		}

		if index >= storeVector.Count() {
			return nil, NewError(
				self.Location,
				ctx.NewStringf("invalid vector access with index %v (vector has a count of %v)", field, storeVector.Count()),
			)
		}

		return storeVector.Get(index), nil
	}

	accessMap := func(storeMap *Map) (Value, error) {
		lookup, ok := storeMap.Lookup(field)
		if !ok {
			return nil, NewError(
				self.Location,
				ctx.NewStringf("invalid map access with field %v", field),
			)
		}

		return lookup, nil
	}

	if storeVector, ok := store.(*Vector); ok {
		return accessVector(storeVector)
	}
	if storeMap, ok := store.(*Map); ok {
		return accessMap(storeMap)
	}
	if storeReference, ok := store.(*Reference); ok {
		storeDeref := storeReference.data
		if storeDerefVector, ok := storeDeref.(*Vector); ok {
			return accessVector(storeDerefVector)
		}
		if storeDerefMap, ok := storeDeref.(*Map); ok {
			return accessMap(storeDerefMap)
		}
		return nil, NewError(
			self.Location,
			ctx.NewStringf("invalid reference to %s access with field %v", storeDeref.Typename(), field),
		)
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted to access field of type %s with type %s", store.Typename(), field.Typename()),
	)
}

type AstExpressionAccessScope struct {
	Location *SourceLocation // Optional
	Store    AstExpression
	Field    *AstIdentifier
}

func (self AstExpressionAccessScope) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionAccessScope) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("store"), self.Store.IntoValue(ctx)},
		{ctx.NewString("field"), self.Field.IntoValue(ctx)},
	})
}

func (self *AstExpressionAccessScope) Eval(ctx *Context, env *Environment) (Value, error) {
	store, err := self.Store.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	field := self.Field.Name

	accessMap := func(storeMap *Map) (Value, error) {
		lookup, ok := storeMap.Lookup(field)
		if !ok {
			return nil, NewError(
				self.Location,
				ctx.NewStringf("invalid map access with field %v", field),
			)
		}

		return lookup, nil
	}

	if storeMap, ok := store.(*Map); ok {
		return accessMap(storeMap)
	}
	if storeReference, ok := store.(*Reference); ok {
		storeDeref := storeReference.data
		if storeDerefMap, ok := storeDeref.(*Map); ok {
			return accessMap(storeDerefMap)
		}
		return nil, NewError(
			self.Location,
			ctx.NewStringf("invalid reference to %s access with field %v", storeDeref.Typename(), field),
		)
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("attempted to access field of type %s", store.Typename()),
	)
}

type AstExpressionAccessDot struct {
	Location *SourceLocation // Optional
	Store    AstExpression
	Field    *AstIdentifier
}

func (self AstExpressionAccessDot) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionAccessDot) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("store"), self.Store.IntoValue(ctx)},
		{ctx.NewString("field"), self.Field.IntoValue(ctx)},
	})
}

func (self *AstExpressionAccessDot) Eval(ctx *Context, env *Environment) (Value, error) {
	store, err := self.Store.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	field := self.Field.Name

	// When directly reading property via dot access, prioritize the fields
	// of value itself *before* looking at the fields of the value's
	// metamap. This is done so that operations such as:
	//
	//   somemap.foo
	//
	// will find the field "foo" rather than a metafunction `foo` in the
	// map, which is almost certainly the desired behavior for nominal
	// property lookup.
	if m, ok := store.(*Map); ok {
		lookup, ok := m.Lookup(field)
		if ok {
			return lookup, nil
		}
	}

	if store.Meta(ctx) != nil {
		lookup, ok := store.Meta(ctx).Lookup(field)
		if ok {
			return lookup, nil
		}
	}

	// Special case where a reference value is implicitly dereferenced when
	// accessing the target field.
	if reference, ok := store.(*Reference); ok {
		storeDeref := reference.data

		// Prioritize fields of the value itself *before* looking at the
		// fields of the value's metamap.
		if m, ok := storeDeref.(*Map); ok {
			lookup, ok := m.Lookup(field)
			if ok {
				return lookup, nil
			}
		}

		if storeDeref.Meta(ctx) != nil {
			lookup, ok := storeDeref.Meta(ctx).Lookup(field)
			if ok {
				return lookup, nil
			}
		}

		return nil, NewError(
			self.Location,
			ctx.NewStringf("invalid reference to %s access with field %v", storeDeref.Typename(), field),
		)
	}

	return nil, NewError(
		self.Location,
		ctx.NewStringf("invalid %s access with field %v", store.Typename(), field),
	)
}

type AstExpressionMkref struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
}

func (self AstExpressionMkref) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionMkref) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
	})
}

// Returns the constructed reference value as well as the full list of values
// marked as referenced (access chain plus the returned referenced value). The
// caller may choose to unmark the list of values at the end of the current
// lexical scope.
func (self *AstExpressionMkref) eval(ctx *Context, env *Environment) (*Reference, []Value, error) {
	chain := []Value{}
	value, err := evalLvalue(self.Lhs, ctx, env, &chain)
	if err != nil {
		for _, v := range chain {
			unmarkReferenced(v)
		}
		return nil, nil, err
	}
	return ctx.newReference(value), append(chain, value), nil
}

func (self *AstExpressionMkref) Eval(ctx *Context, env *Environment) (Value, error) {
	// References may only be constructed at specific points in a program:
	//
	// + From an implicit reference to self created when calling a function
	//   declared with function.&(self, args...) { ... } => foo.fn(bar)
	// + With the reference operator .& applied to function argument at the
	//   call site of an arbitrary function invocation => fn(foo.&, bar, baz.&)
	// + A key reference or value reference declared as an iteration variable
	//   in a for-loop => for k.& in x { ... } and for k, v.& in x { ... }
	//
	// Each of these places has dedicated syntax that is explicitly parsed as a
	// special case, and evaluated by the interpreter using the internal
	// AstExpressionMkref.eval() function.
	return nil, NewError(
		self.Location,
		ctx.NewString("invalid reference operator use"),
	)
}

type AstExpressionDeref struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
}

func (self AstExpressionDeref) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionDeref) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
	})
}

func (self *AstExpressionDeref) Eval(ctx *Context, env *Environment) (Value, error) {
	value, err := self.Lhs.Eval(ctx, env)
	if err != nil {
		return nil, err
	}

	reference, ok := value.(*Reference)
	if !ok {
		return nil, NewError(
			self.Location,
			ctx.NewStringf("attempted dereference of non-reference type %s", value.Typename()),
		)
	}

	return reference.data, nil
}

type AstExpressionFunctionCall struct {
	Location  *SourceLocation // Optional
	Function  AstExpression
	Arguments []AstExpression
}

func (self AstExpressionFunctionCall) ExpressionLocation() *SourceLocation {
	return self.Location
}

func (self AstExpressionFunctionCall) IntoValue(ctx *Context) Value {
	arguments := ctx.NewEmptyVector()
	for _, argument := range self.Arguments {
		_ = arguments.Push(argument.IntoValue(ctx))
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("function"), self.Function.IntoValue(ctx)},
		{ctx.NewString("arguments"), arguments},
	})
}

func (self *AstExpressionFunctionCall) Eval(ctx *Context, env *Environment) (Value, error) {
	var function Value = nil
	var callableSelfArgument Value = nil
	var err error = nil
	if accessDot, ok := self.Function.(*AstExpressionAccessDot); ok {
		// Special case when dot access is used for a function call. An
		// implicit `self` argument is passed to the function, either by value
		// or by reference, depending on whether the function was declared
		// with:
		//
		//	function(self, ...) { ... }   # pass by value
		//	function.&(self, ...) { ... } # pass by reference
		chain := []Value{}
		defer func() {
			for _, value := range chain {
				unmarkReferenced(value)
			}
		}()
		store, err := evalLvalue(accessDot.Store, ctx, env, &chain)
		if err != nil {
			return nil, err
		}

		storeIsSelfReference := false
		if meta := store.Meta(ctx); meta != nil {
			// Attempt value meta lookup.
			function, _ = meta.Lookup(accessDot.Field.Name)
		}
		if function == nil {
			if storeReference, ok := store.(*Reference); ok {
				// Attempt implicit value dereference meta lookup.
				if meta := storeReference.data.Meta(ctx); meta != nil {
					storeIsSelfReference = true
					function, _ = meta.Lookup(accessDot.Field.Name)
				}
			}
		}
		if function == nil {
			if storeReference, ok := store.(*Reference); ok {
				return nil, NewError(
					self.Location,
					ctx.NewStringf("invalid method access on type reference to %s with name %v", storeReference.data.Typename(), accessDot.Field.Name),
				)
			}
			return nil, NewError(
				self.Location,
				ctx.NewStringf("invalid method access on type %s with name %v", store.Typename(), accessDot.Field.Name),
			)
		}

		// Construct the implicit `self` argument, which is either going to be
		// the lhs store by copy (value -> pass by value), the lhs store by new
		// reference (value.& -> pass by reference), the dereferenced lhs store
		// by copy (value.* -> pass by value), or a passthrough of the existing
		// reference (pass by reference).
		if callableSelfIsPassedByReference(function) {
			// function.&(self, ...) -> pass by reference
			if storeIsSelfReference {
				// Reference passthrough (auto-deref)
				callableSelfArgument = store
			} else {
				// value.& -> pass by reference
				callableSelfArgument = ctx.newReference(store)
				// The implicit `self` reference is guaranteed not to escape
				// the lexical environment of the callee, and can be safely
				// unmarked after control returns from the invoked function.
				defer unmarkReferenced(store)
			}
		} else {
			// function(self, ...) -> pass by value
			if storeIsSelfReference {
				// value.* -> pass by value (auto-deref)
				callableSelfArgument = store.(*Reference).data.Copy()
			} else {
				// value -> pass by value
				callableSelfArgument = store.Copy()
			}
			// The store has been Copy()-ed, so values along the store access
			// chain are no longer being referenced, and should (conceptually
			// at least) not outlive the resulting Copy()-ed value.
			for _, value := range chain {
				unmarkReferenced(value)
			}
			chain = nil
		}
	} else {
		function, err = self.Function.Eval(ctx, env)
		if err != nil {
			return nil, err
		}
	}

	capacity := len(self.Arguments)
	if callableSelfArgument != nil {
		capacity += 1
	}
	arguments := make([]Value, 0, capacity)
	if callableSelfArgument != nil {
		arguments = append(arguments, callableSelfArgument)
	}

	// Arguments passed by reference with the .& operator are guaranteed not to
	// escape the lexical environment of the callee, and can be safely unmarked
	// after control returns from the invoked function.
	var referenced []Value
	defer func() {
		for _, value := range referenced {
			unmarkReferenced(value)
		}
	}()

	for _, argument := range self.Arguments {
		if argumentMkref, ok := argument.(*AstExpressionMkref); ok {
			reference, marked, err := argumentMkref.eval(ctx, env)
			if err != nil {
				return nil, err
			}
			referenced = append(referenced, marked...)
			arguments = append(arguments, reference)
			continue
		}

		result, err := argument.Eval(ctx, env)
		if err != nil {
			return nil, err
		}
		arguments = append(arguments, moveOrCopy(result))
	}

	return call(ctx, self.Location, function, arguments)
}

type AstBlock struct {
	Location   *SourceLocation // Optional
	Statements []AstStatement
}

func (self AstBlock) IntoValue(ctx *Context) Value {
	statements := ctx.NewEmptyVector()
	for _, statement := range self.Statements {
		_ = statements.Push(statement.IntoValue(ctx))
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("statements"), statements},
	})
}

func (self *AstBlock) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	for _, statement := range self.Statements {
		cflow, error := statement.Eval(ctx, env)
		if error != nil {
			return ControlFlow{}, error
		}
		if cflow.Kind != ControlFlowNone {
			return cflow, nil
		}
	}
	return ControlFlow{}, nil
}

type AstConditional struct {
	Location  *SourceLocation // Optional
	Condition AstExpression
	Body      *AstBlock
}

func (self AstConditional) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("condition"), self.Condition.IntoValue(ctx)},
		{ctx.NewString("body"), self.Body.IntoValue(ctx)},
	})
}

func (self AstConditional) exec(ctx *Context, env *Environment) (ControlFlow, bool, error) {
	value, error := self.Condition.Eval(ctx, env)
	if error != nil {
		return ControlFlow{}, false, error
	}

	valueBoolean, ok := value.(*Boolean)
	if !ok {
		return ControlFlow{}, false, NewError(
			self.Location,
			ctx.NewStringf("conditional with non-boolean type %s", value.Typename()),
		)
	}

	if valueBoolean.data {
		env := NewEnvironment(env)
		result, err := self.Body.Eval(ctx, env)
		env.tryReuse()
		return result, true, err
	}

	return ControlFlow{}, false, nil
}

func (self *AstConditional) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	result, _, err := self.exec(ctx, env)
	return result, err
}

type AstStatementLet struct {
	Location   *SourceLocation // Optional
	Identifier *AstIdentifier
	Expression AstExpression
}

func (self AstStatementLet) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementLet) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("identifier"), self.Identifier.IntoValue(ctx)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstStatementLet) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	rhs, error := self.Expression.Eval(ctx, env)
	if error != nil {
		return ControlFlow{}, error
	}
	if rhsReference, ok := rhs.(*Reference); ok {
		return ControlFlow{}, NewError(
			self.Location,
			ctx.NewStringf("attempted assignment statement with type reference to %v", rhsReference.data.Typename()),
		)
	}

	env.letWithLocation(self.Identifier.Name.data, moveOrCopy(rhs), self.Location)

	return ControlFlow{}, nil
}

type AstStatementIfElifElse struct {
	Location     *SourceLocation // Optional
	Conditionals []*AstConditional
	ElseBlock    *AstBlock // Optional
}

func (self AstStatementIfElifElse) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementIfElifElse) IntoValue(ctx *Context) Value {
	conditionals := ctx.NewEmptyVector()
	for _, conditional := range self.Conditionals {
		_ = conditionals.Push(conditional.IntoValue(ctx))
	}
	var elseBlock Value = ctx.NewNull()
	if self.ElseBlock != nil {
		elseBlock = self.ElseBlock.IntoValue(ctx)
	}
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("conditionals"), conditionals},
		{ctx.NewString("else_block"), elseBlock},
	})
}

func (self *AstStatementIfElifElse) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	for _, conditional := range self.Conditionals {
		result, executed, err := conditional.exec(ctx, env)
		if err != nil {
			return ControlFlow{}, err
		}
		if executed {
			return result, nil
		}
	}

	if self.ElseBlock != nil {
		elseEnv := NewEnvironment(env)
		result, err := self.ElseBlock.Eval(ctx, elseEnv)
		elseEnv.tryReuse()
		return result, err
	}

	return ControlFlow{}, nil
}

type AstStatementFor struct {
	Location     *SourceLocation // Optional
	IdentifierK  *AstIdentifier
	IdentifierV  *AstIdentifier // Optional
	KIsReference bool
	VIsReference bool
	Collection   AstExpression
	Block        *AstBlock
}

func (self AstStatementFor) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementFor) IntoValue(ctx *Context) Value {
	var identifierV Value = ctx.NewNull()
	if self.IdentifierV != nil {
		identifierV = self.IdentifierV.IntoValue(ctx)
	}

	var vIsReference Value = ctx.NewNull()
	if self.IdentifierV != nil {
		vIsReference = ctx.NewBoolean(self.VIsReference)
	}

	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("identifier_k"), self.IdentifierK.IntoValue(ctx)},
		{ctx.NewString("identifier_v"), identifierV},
		{ctx.NewString("k_is_reference"), ctx.NewBoolean(self.KIsReference)},
		{ctx.NewString("v_is_reference"), vIsReference},
		{ctx.NewString("collection"), self.Collection.IntoValue(ctx)},
		{ctx.NewString("block"), self.Block.IntoValue(ctx)},
	})
}

func (self *AstStatementFor) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	isReferenceIteration := self.KIsReference || self.VIsReference
	var collection Value = nil
	var err error = nil

	if isReferenceIteration {
		// Reference iteration aliases elements from the original collection.
		// The collection is specifically *not* Copy()-ed here, since updates
		// through referenced values should be observed in that original
		// collection.
		//
		// The referenced collection can be safely unmarked after iteration, as
		// collection is local to this Eval() call, cannot be directly copied,
		// every value element that is iterated over is created via a Copy()
		// operation, and any key or value reference to a collection element
		// will not escape the lexical scope in which it was created.
		chain := []Value{}
		defer func() {
			for _, value := range chain {
				unmarkReferenced(value)
			}
		}()
		collection, err = evalLvalue(self.Collection, ctx, env, &chain)
		if err != nil {
			return ControlFlow{}, err
		}
		if reference, ok := collection.(*Reference); ok {
			// Auto-deref.
			collection = reference.data
		}
		collection.CopyOnWrite()
		markReferenced(collection)
		defer unmarkReferenced(collection)
	} else {
		// Value iteration iterates over copies of each element, so we iterate
		// over a shallow copy of the collection to allow modification of that
		// original collection during iteration.
		collection, err = self.Collection.Eval(ctx, env)
		if err != nil {
			return ControlFlow{}, err
		}
		if reference, ok := collection.(*Reference); ok {
			// Auto-deref.
			collection = reference.data
		}
		// The collection can be safely unmarked after iteration, as collection
		// is local to this Eval() call, cannot be directly copied, and every
		// element that is iterated over is created via a Copy() operation.
		collection = collection.Copy()
		defer unmarkUsed(collection)
	}

	if metaFunction, ok := MetaFunction(ctx, collection, ctx.constStringNext); ok {
		if self.IdentifierV != nil {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("attempted key-value iteration over iterator of type %s", collection.Typename()),
			)
		}
		if self.KIsReference {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("cannot use a key-reference over iterator of type %s", collection.Typename()),
			)
		}

		if !callableSelfIsPassedByReference(metaFunction) {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewString("iterator next must receive self by reference (declared with function.&(self))"),
			)
		}
		reference := ctx.newReference(collection)
		defer unmarkReferenced(collection)
		for {
			iterated, err := call(ctx, self.Location, metaFunction, []Value{reference})
			if err != nil {
				if error, ok := err.(Error); ok {
					if _, ok := error.Value.(*Null); ok {
						break // end-of-iteration
					}
				}
				return ControlFlow{}, err
			}
			loopEnv := NewEnvironment(env)
			loopEnv.letWithLocation(self.IdentifierK.Name.data, moveOrCopy(iterated), self.IdentifierK.Location)
			result, err := self.Block.Eval(ctx, loopEnv)
			loopEnv.tryReuse()
			if err != nil {
				return ControlFlow{}, err
			}
			if result.Kind == ControlFlowReturn {
				return result, nil
			}
			if result.Kind == ControlFlowBreak {
				return ControlFlow{}, nil
			}
			if result.Kind == ControlFlowContinue {
				continue
			}
		}
	} else if collectionNumber, ok := collection.(*Number); ok {
		if self.IdentifierV != nil {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("attempted key-value iteration over type %s", collection.Typename()),
			)
		}
		if self.KIsReference {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("cannot use a key-reference over type %s", collection.Typename()),
			)
		}
		collectionInteger, err := ValueAsIndex(collectionNumber)
		if err != nil {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewString(err.Error()),
			)
		}
		for i := range collectionInteger {
			loopEnv := NewEnvironment(env)
			loopEnv.letWithLocation(self.IdentifierK.Name.data, ctx.NewNumber(float64(i)), self.IdentifierK.Location)
			result, err := self.Block.Eval(ctx, loopEnv)
			loopEnv.tryReuse()
			if err != nil {
				return ControlFlow{}, err
			}
			if result.Kind == ControlFlowReturn {
				return result, nil
			}
			if result.Kind == ControlFlowBreak {
				return ControlFlow{}, nil
			}
			if result.Kind == ControlFlowContinue {
				continue
			}
		}
	} else if collectionVector, ok := collection.(*Vector); ok {
		if self.IdentifierV != nil {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("attempted key-value iteration over type %s", collection.Typename()),
			)
		}
		elements := collectionVector.elements()
		if isReferenceIteration {
			// Use a separate copy of the vector elements so that modification
			// to the collection during iteration does not change the sequence
			// of iteration. Only required for reference iteration, as value
			// iteration is already iterating over a copy of the collection.
			elements = collectionVector.Elements()
		}
		for _, x := range elements {
			var k Value = nil
			if self.KIsReference {
				k = ctx.newReference(x)
			} else {
				k = x.Copy()
			}
			loopEnv := NewEnvironment(env)
			loopEnv.letWithLocation(self.IdentifierK.Name.data, k, self.IdentifierK.Location)
			result, err := self.Block.Eval(ctx, loopEnv)
			if self.KIsReference {
				unmarkReferenced(x)
			}
			loopEnv.tryReuse()
			if err != nil {
				return ControlFlow{}, err
			}
			if result.Kind == ControlFlowReturn {
				return result, nil
			}
			if result.Kind == ControlFlowBreak {
				return ControlFlow{}, nil
			}
			if result.Kind == ControlFlowContinue {
				continue
			}
		}
	} else if collectionMap, ok := collection.(*Map); ok {
		if self.KIsReference {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("cannot use a key-reference over type %s", collection.Typename()),
			)
		}
		// Save the list of key-value pairs so that modification to the
		// collection during iteration does not change the sequence of
		// iteration.
		pairs := collectionMap.Pairs()
		for _, pair := range pairs {
			loopEnv := NewEnvironment(env)
			loopEnv.letWithLocation(self.IdentifierK.Name.data, pair.Key.Copy(), self.IdentifierK.Location)
			if self.IdentifierV != nil {
				var v Value = nil
				if self.VIsReference {
					v = ctx.newReference(pair.Value)
				} else {
					v = pair.Value.Copy()
				}
				loopEnv.letWithLocation(self.IdentifierV.Name.data, v, self.IdentifierV.Location)
			}
			result, err := self.Block.Eval(ctx, loopEnv)
			if self.VIsReference {
				unmarkReferenced(pair.Value)
			}
			loopEnv.tryReuse()
			if err != nil {
				return ControlFlow{}, err
			}
			if result.Kind == ControlFlowReturn {
				return result, nil
			}
			if result.Kind == ControlFlowBreak {
				return ControlFlow{}, nil
			}
			if result.Kind == ControlFlowContinue {
				continue
			}
		}
	} else if collectionSet, ok := collection.(*Set); ok {
		if self.IdentifierV != nil {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("attempted key-value iteration over type %s", collection.Typename()),
			)
		}
		if self.KIsReference {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("cannot use a key-reference over type %s", collection.Typename()),
			)
		}
		for _, element := range collectionSet.Elements() {
			loopEnv := NewEnvironment(env)
			loopEnv.letWithLocation(self.IdentifierK.Name.data, element.Copy(), self.IdentifierK.Location)
			result, err := self.Block.Eval(ctx, loopEnv)
			loopEnv.tryReuse()
			if err != nil {
				return ControlFlow{}, err
			}
			if result.Kind == ControlFlowReturn {
				return result, nil
			}
			if result.Kind == ControlFlowBreak {
				return ControlFlow{}, nil
			}
			if result.Kind == ControlFlowContinue {
				continue
			}
		}
	} else {
		return ControlFlow{}, NewError(
			self.Location,
			ctx.NewStringf("attempted iteration over type %s", collection.Typename()),
		)
	}

	return ControlFlow{}, nil
}

type AstStatementWhile struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
	Block      *AstBlock
}

func (self AstStatementWhile) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementWhile) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
		{ctx.NewString("block"), self.Block.IntoValue(ctx)},
	})
}

func (self *AstStatementWhile) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	for {
		expression, error := self.Expression.Eval(ctx, env)
		if error != nil {
			return ControlFlow{}, error
		}

		expressionBoolean, ok := expression.(*Boolean)
		if !ok {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("conditional with non-boolean type %s", expression.Typename()),
			)
		}

		if !expressionBoolean.data {
			break
		}

		loopEnv := NewEnvironment(env)
		result, err := self.Block.Eval(ctx, loopEnv)
		loopEnv.tryReuse()
		if err != nil {
			return ControlFlow{}, err
		}
		if result.Kind == ControlFlowReturn {
			return result, nil
		}
		if result.Kind == ControlFlowBreak {
			return ControlFlow{}, nil
		}
		if result.Kind == ControlFlowContinue {
			continue
		}
	}

	return ControlFlow{}, nil
}

type AstStatementBreak struct {
	Location *SourceLocation // Optional
}

func (self AstStatementBreak) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementBreak) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
	})
}

func (self *AstStatementBreak) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	return ControlFlow{ControlFlowBreak, self.Location, nil}, nil
}

type AstStatementContinue struct {
	Location *SourceLocation // Optional
}

func (self AstStatementContinue) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementContinue) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
	})
}

func (self *AstStatementContinue) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	return ControlFlow{ControlFlowContinue, self.Location, nil}, nil
}

type AstStatementTry struct {
	Location        *SourceLocation // Optional
	TryBlock        *AstBlock
	CatchIdentifier *AstIdentifier // Optional
	CatchBlock      *AstBlock
}

func (self AstStatementTry) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementTry) IntoValue(ctx *Context) Value {
	var catchIdentifier Value = ctx.NewNull()
	if self.CatchIdentifier != nil {
		catchIdentifier = self.CatchIdentifier.IntoValue(ctx)
	}

	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("try_block"), self.TryBlock.IntoValue(ctx)},
		{ctx.NewString("catch_identifier"), catchIdentifier},
		{ctx.NewString("catch_block"), self.CatchBlock.IntoValue(ctx)},
	})
}

func (self *AstStatementTry) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	tryEnv := NewEnvironment(env)
	result, err := self.TryBlock.Eval(ctx, tryEnv)
	tryEnv.tryReuse()
	if err != nil {
		if e, ok := err.(Error); ok {
			catchEnv := NewEnvironment(env)
			catchValue := e.Value.Copy()
			if self.CatchIdentifier != nil {
				catchEnv.letWithLocation(self.CatchIdentifier.Name.data, catchValue, self.CatchIdentifier.Location)
			}
			result, err := self.CatchBlock.Eval(ctx, catchEnv)
			catchEnv.tryReuse()
			return result, err
		}
		if e, ok := err.(ParseError); ok {
			catchEnv := NewEnvironment(env)
			catchValue := ctx.NewString(e.why)
			if self.CatchIdentifier != nil {
				catchEnv.letWithLocation(self.CatchIdentifier.Name.data, catchValue, self.CatchIdentifier.Location)
			}
			result, err := self.CatchBlock.Eval(ctx, catchEnv)
			catchEnv.tryReuse()
			return result, err
		}
		return ControlFlow{}, err
	}
	if result.Kind == ControlFlowReturn {
		return result, nil
	}
	if result.Kind == ControlFlowBreak {
		return result, nil
	}
	if result.Kind == ControlFlowContinue {
		return result, nil
	}
	return ControlFlow{}, nil
}

type AstStatementError struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
}

func (self AstStatementError) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementError) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstStatementError) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return ControlFlow{}, err
	}
	if valueReference, ok := value.(*Reference); ok {
		return ControlFlow{}, NewError(
			self.Location,
			ctx.NewStringf("attempted error statement with type reference to %v", valueReference.data.Typename()),
		)
	}

	return ControlFlow{}, NewError(self.Location, moveOrCopy(value))
}

type AstStatementReturn struct {
	Location   *SourceLocation // Optional
	Expression AstExpression   // Optional
}

func (self AstStatementReturn) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementReturn) IntoValue(ctx *Context) Value {
	var expression Value = ctx.NewNull()
	if self.Expression != nil {
		expression = self.Expression.IntoValue(ctx)
	}

	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), expression},
	})
}

func (self *AstStatementReturn) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	if self.Expression == nil {
		return ControlFlow{ControlFlowReturn, self.Location, ctx.NewNull()}, nil
	}

	value, err := self.Expression.Eval(ctx, env)
	if err != nil {
		return ControlFlow{}, err
	}
	if valueReference, ok := value.(*Reference); ok {
		return ControlFlow{}, NewError(
			self.Location,
			ctx.NewStringf("attempted return statement with type reference to %v", valueReference.data.Typename()),
		)
	}

	return ControlFlow{ControlFlowReturn, self.Location, moveOrCopy(value)}, nil
}

type AstStatementAssignment struct {
	Location *SourceLocation // Optional
	Lhs      AstExpression
	Rhs      AstExpression
}

func (self AstStatementAssignment) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementAssignment) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("lhs"), self.Lhs.IntoValue(ctx)},
		{ctx.NewString("rhs"), self.Rhs.IntoValue(ctx)},
	})
}

// The evalLvalue() function is similar to the Eval() method associated with
// every AstExpression, but is intended to be used specifically for expressions
// on the left hand side of an assignment statement. Unlike Eval(), this
// function will recursively perform a copy-on-write operation when an index,
// scope, or dot access expression is encountered *before* performing that
// access operation, so that modification of nested values will not mutate
// shared objects pointed to by semantically separate values.
//
// Each value in the post-copy-on-write access chain is marked as referenced
// and appended to `*chain`. It is the responsibility of the caller to unmark
// those references after the duration in which the lvalue is live.
//
// The returned value is *not* copied or marked.
func evalLvalue(expr AstExpression, ctx *Context, env *Environment, chain *[]Value) (Value, error) {
	if exprGrouped, ok := expr.(*AstExpressionGrouped); ok {
		return evalLvalue(exprGrouped.Expression, ctx, env, chain)
	}

	if exprAccessIndex, ok := expr.(*AstExpressionAccessIndex); ok {
		innerStore, err := evalLvalue(exprAccessIndex.Store, ctx, env, chain)
		if err != nil {
			return nil, err
		}
		innerStore.CopyOnWrite()
		markReferenced(innerStore)
		*chain = append(*chain, innerStore)

		field, err := exprAccessIndex.Field.Eval(ctx, env)
		if err != nil {
			return nil, err
		}

		accessVector := func(storeVector *Vector) (Value, error) {
			index, err := ValueAsIndex(field)
			if err != nil {
				return nil, NewError(
					exprAccessIndex.Location,
					ctx.NewStringf("invalid vector access with index %v (%s)", field, err.Error()),
				)
			}

			if index >= storeVector.Count() {
				return nil, NewError(
					exprAccessIndex.Location,
					ctx.NewStringf("invalid vector access with index %v (vector has a count of %v)", field, storeVector.Count()),
				)
			}

			return storeVector.Get(index), nil
		}

		accessMap := func(storeMap *Map) (Value, error) {
			lookup, ok := storeMap.Lookup(field)
			if !ok {
				return nil, NewError(
					exprAccessIndex.Location,
					ctx.NewStringf("invalid map access with field %v", field),
				)
			}

			return lookup, nil
		}

		if storeVector, ok := innerStore.(*Vector); ok {
			return accessVector(storeVector)
		}
		if storeMap, ok := innerStore.(*Map); ok {
			return accessMap(storeMap)
		}
		if storeReference, ok := innerStore.(*Reference); ok {
			storeDeref := storeReference.data
			storeDeref.CopyOnWrite()
			markReferenced(storeDeref)
			*chain = append(*chain, storeDeref)

			if storeDerefVector, ok := storeDeref.(*Vector); ok {
				return accessVector(storeDerefVector)
			}
			if storeDerefMap, ok := storeDeref.(*Map); ok {
				return accessMap(storeDerefMap)
			}
			return nil, NewError(
				exprAccessIndex.Location,
				ctx.NewStringf("invalid reference to %s access with field %v", storeDeref.Typename(), field),
			)
		}

		return nil, NewError(
			exprAccessIndex.Location,
			ctx.NewStringf("attempted to access field of type %s with type %s", innerStore.Typename(), field.Typename()),
		)
	}

	if exprAccessScope, ok := expr.(*AstExpressionAccessScope); ok {
		innerStore, err := evalLvalue(exprAccessScope.Store, ctx, env, chain)
		if err != nil {
			return nil, err
		}
		innerStore.CopyOnWrite()
		markReferenced(innerStore)
		*chain = append(*chain, innerStore)

		field := exprAccessScope.Field.Name

		accessMap := func(storeMap *Map) (Value, error) {
			lookup, ok := storeMap.Lookup(field)
			if !ok {
				return nil, NewError(
					exprAccessScope.Location,
					ctx.NewStringf("invalid map access with field %v", field),
				)
			}

			return lookup, nil
		}

		if storeMap, ok := innerStore.(*Map); ok {
			return accessMap(storeMap)
		}
		if storeReference, ok := innerStore.(*Reference); ok {
			storeDeref := storeReference.data
			storeDeref.CopyOnWrite()
			markReferenced(storeDeref)
			*chain = append(*chain, storeDeref)

			if storeDerefMap, ok := storeDeref.(*Map); ok {
				return accessMap(storeDerefMap)
			}
			return nil, NewError(
				exprAccessScope.Location,
				ctx.NewStringf("invalid reference to %s access with field %v", storeDeref.Typename(), field),
			)
		}

		return nil, NewError(
			exprAccessScope.Location,
			ctx.NewStringf("attempted to access field of type %s", innerStore.Typename()),
		)
	}

	if exprAccessDot, ok := expr.(*AstExpressionAccessDot); ok {
		innerStore, err := evalLvalue(exprAccessDot.Store, ctx, env, chain)
		if err != nil {
			return nil, err
		}
		innerStore.CopyOnWrite()
		markReferenced(innerStore)
		*chain = append(*chain, innerStore)

		field := exprAccessDot.Field.Name

		accessMap := func(storeMap *Map) (Value, error) {
			lookup, ok := storeMap.Lookup(field)
			if !ok {
				return nil, NewError(
					exprAccessDot.Location,
					ctx.NewStringf("invalid map access with field %v", field),
				)
			}

			return lookup, nil
		}

		if storeMap, ok := innerStore.(*Map); ok {
			return accessMap(storeMap)
		}
		if storeReference, ok := innerStore.(*Reference); ok {
			storeDeref := storeReference.data
			storeDeref.CopyOnWrite()
			markReferenced(storeDeref)
			*chain = append(*chain, storeDeref)

			if storeDerefMap, ok := storeDeref.(*Map); ok {
				return accessMap(storeDerefMap)
			}
			return nil, NewError(
				exprAccessDot.Location,
				ctx.NewStringf("invalid reference to %s access with field %v", storeDeref.Typename(), field),
			)
		}

		return nil, NewError(
			exprAccessDot.Location,
			ctx.NewStringf("invalid %s access with field %v", innerStore.Typename(), field),
		)
	}

	return expr.Eval(ctx, env)
}

func (self *AstStatementAssignment) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	// Special case for identifier assignment, where we can directly update
	// the environment using `Environment.Set`.
	if lhsIdentifier, ok := self.Lhs.(*AstExpressionIdentifier); ok {
		rhs, err := self.Rhs.Eval(ctx, env)
		if err != nil {
			return ControlFlow{}, err
		}
		if rhsReference, ok := rhs.(*Reference); ok {
			return ControlFlow{}, NewError(
				self.Location,
				ctx.NewStringf("attempted assignment statement with type reference to %v", rhsReference.data.Typename()),
			)
		}

		err = env.Set(lhsIdentifier.Name.data, moveOrCopy(rhs))
		if err != nil {
			return ControlFlow{}, NewError(self.Location, ctx.NewString(err.Error()))
		}

		return ControlFlow{}, nil
	}

	var store Value
	var field Value
	var err error
	chain := []Value{}
	defer func() {
		for _, value := range chain {
			unmarkReferenced(value)
		}
	}()

	if lhsAccessIndex, ok := self.Lhs.(*AstExpressionAccessIndex); ok {
		store, err = evalLvalue(lhsAccessIndex.Store, ctx, env, &chain)
		if err != nil {
			return ControlFlow{}, err
		}
		field, err = lhsAccessIndex.Field.Eval(ctx, env)
		if err != nil {
			return ControlFlow{}, err
		}
	} else if lhsAccessDot, ok := self.Lhs.(*AstExpressionAccessDot); ok {
		store, err = evalLvalue(lhsAccessDot.Store, ctx, env, &chain)
		if err != nil {
			return ControlFlow{}, err
		}
		field = lhsAccessDot.Field.Name
	} else if lhsAccessScope, ok := self.Lhs.(*AstExpressionAccessScope); ok {
		store, err = evalLvalue(lhsAccessScope.Store, ctx, env, &chain)
		if err != nil {
			return ControlFlow{}, err
		}
		field = lhsAccessScope.Field.Name
	} else {
		return ControlFlow{}, NewError(
			self.Location,
			ctx.NewString("attempted assignment to non-lvalue"),
		)
	}

	rhs, err := self.Rhs.Eval(ctx, env)
	if err != nil {
		return ControlFlow{}, err
	}

	assignVector := func(storeVector *Vector) error {
		index, err := ValueAsIndex(field)
		if err != nil {
			return NewError(
				self.Location,
				ctx.NewStringf("invalid vector assignment with index %v (%s)", field, err.Error()),
			)
		}

		if index >= storeVector.Count() {
			return NewError(
				self.Location,
				ctx.NewStringf("invalid vector assignment with index %v (vector has a count of %v)", field, storeVector.Count()),
			)
		}

		err = storeVector.Set(index, moveOrCopy(rhs))
		if err != nil {
			return NewError(
				self.Location,
				ctx.NewStringf("invalid vector assignment with index %v (%s)", field, err.Error()),
			)
		}

		return nil
	}

	assignMap := func(storeMap *Map) error {
		err := storeMap.Insert(moveOrCopy(field), moveOrCopy(rhs))
		if err != nil {
			return NewError(
				self.Location,
				ctx.NewStringf("invalid map assignment with key %v (%s)", field, err.Error()),
			)
		}

		return nil
	}

	if storeVector, ok := store.(*Vector); ok {
		if _, lhsIsAccessIndex := self.Lhs.(*AstExpressionAccessIndex); lhsIsAccessIndex {
			return ControlFlow{}, assignVector(storeVector)
		}
	}
	if storeMap, ok := store.(*Map); ok {
		return ControlFlow{}, assignMap(storeMap)
	}
	if storeReference, ok := store.(*Reference); ok {
		storeDeref := storeReference.data
		if storeDerefVector, ok := storeDeref.(*Vector); ok {
			if _, lhsIsAccessIndex := self.Lhs.(*AstExpressionAccessIndex); lhsIsAccessIndex {
				return ControlFlow{}, assignVector(storeDerefVector)
			}
		}
		if storeDerefMap, ok := storeDeref.(*Map); ok {
			return ControlFlow{}, assignMap(storeDerefMap)
		}
		return ControlFlow{}, NewError(
			self.Location,
			ctx.NewStringf("invalid reference to %s access with field %v", storeDeref.Typename(), field),
		)
	}

	return ControlFlow{}, NewError(
		self.Location,
		ctx.NewStringf("attempted access into type %s with type %s", store.Typename(), field.Typename()),
	)
}

type AstStatementExpression struct {
	Location   *SourceLocation // Optional
	Expression AstExpression
}

func (self AstStatementExpression) StatementLocation() *SourceLocation {
	return self.Location
}

func (self AstStatementExpression) IntoValue(ctx *Context) Value {
	return ctx.NewMapOrPanic([]MapPair{
		{ctx.NewString("kind"), ctx.NewString(reflect.TypeOf(self).Name())},
		{ctx.NewString("location"), optionalSourceLocationIntoValue(ctx, self.Location)},
		{ctx.NewString("expression"), self.Expression.IntoValue(ctx)},
	})
}

func (self *AstStatementExpression) Eval(ctx *Context, env *Environment) (ControlFlow, error) {
	_, error := self.Expression.Eval(ctx, env)
	if error != nil {
		return ControlFlow{}, error
	}
	return ControlFlow{}, nil
}

// Precedence Levels
const (
	PRECEDENCE_LOWEST  = iota
	PRECEDENCE_OR      = iota // or
	PRECEDENCE_AND     = iota // and
	PRECEDENCE_COMPARE = iota // == != <= >= < > =~ !~
	PRECEDENCE_ADD_SUB = iota // + -
	PRECEDENCE_MUL_DIV = iota // * / %
	PRECEDENCE_PREFIX  = iota // +x -x
	PRECEDENCE_POSTFIX = iota // foo(bar, 123) foo[42] .& .*
)

type Parser struct {
	lexer        *Lexer
	currentToken Token

	precedences       map[string]int
	parseNudFunctions map[string]func(*Parser) (AstExpression, error)
	parseLedFunctions map[string]func(*Parser, AstExpression) (AstExpression, error)
}

func NewParser(lexer *Lexer) (Parser, error) {
	self := Parser{
		lexer:        lexer,
		currentToken: Token{"invalid program", "", lexer.location, nil},

		precedences: map[string]int{
			TOKEN_OR:       PRECEDENCE_OR,
			TOKEN_AND:      PRECEDENCE_AND,
			TOKEN_EQ:       PRECEDENCE_COMPARE,
			TOKEN_NE:       PRECEDENCE_COMPARE,
			TOKEN_LE:       PRECEDENCE_COMPARE,
			TOKEN_GE:       PRECEDENCE_COMPARE,
			TOKEN_LT:       PRECEDENCE_COMPARE,
			TOKEN_GT:       PRECEDENCE_COMPARE,
			TOKEN_EQ_RE:    PRECEDENCE_COMPARE,
			TOKEN_NE_RE:    PRECEDENCE_COMPARE,
			TOKEN_ADD:      PRECEDENCE_ADD_SUB,
			TOKEN_SUB:      PRECEDENCE_ADD_SUB,
			TOKEN_MUL:      PRECEDENCE_MUL_DIV,
			TOKEN_DIV:      PRECEDENCE_MUL_DIV,
			TOKEN_REM:      PRECEDENCE_MUL_DIV,
			TOKEN_LPAREN:   PRECEDENCE_POSTFIX,
			TOKEN_LBRACKET: PRECEDENCE_POSTFIX,
			TOKEN_SCOPE:    PRECEDENCE_POSTFIX,
			TOKEN_DOT:      PRECEDENCE_POSTFIX,
			TOKEN_MKREF:    PRECEDENCE_POSTFIX,
			TOKEN_DEREF:    PRECEDENCE_POSTFIX,
		},
		parseNudFunctions: map[string]func(*Parser) (AstExpression, error){
			TOKEN_IDENTIFIER:   (*Parser).ParseExpressionIdentifier,
			TOKEN_TEMPLATE:     (*Parser).ParseExpressionTemplate,
			TOKEN_NULL:         (*Parser).ParseExpressionNull,
			TOKEN_TRUE:         (*Parser).ParseExpressionBoolean,
			TOKEN_FALSE:        (*Parser).ParseExpressionBoolean,
			TOKEN_NUMBER:       (*Parser).ParseExpressionNumber,
			TOKEN_STRING:       (*Parser).ParseExpressionString,
			TOKEN_REGEXP:       (*Parser).ParseExpressionRegexp,
			TOKEN_REGEXP_GROUP: (*Parser).ParseExpressionRegexpGroup,
			TOKEN_LBRACKET:     (*Parser).ParseExpressionVector,
			TOKEN_MAP:          (*Parser).ParseExpressionMapOrSet,
			TOKEN_SET:          (*Parser).ParseExpressionMapOrSet,
			TOKEN_LBRACE:       (*Parser).ParseExpressionMapOrSet,
			TOKEN_FUNCTION:     (*Parser).ParseExpressionFunction,
			TOKEN_FREEZE:       (*Parser).ParseExpressionFreeze,
			TOKEN_TYPE:         (*Parser).ParseExpressionType,
			TOKEN_NEW:          (*Parser).ParseExpressionNew,
			TOKEN_LPAREN:       (*Parser).ParseExpressionGrouped,
			TOKEN_ADD:          (*Parser).ParseExpressionPositive,
			TOKEN_SUB:          (*Parser).ParseExpressionNegative,
			TOKEN_NOT:          (*Parser).ParseExpressionNot,
		},
		parseLedFunctions: map[string]func(*Parser, AstExpression) (AstExpression, error){
			TOKEN_AND:      (*Parser).ParseExpressionAnd,
			TOKEN_OR:       (*Parser).ParseExpressionOr,
			TOKEN_EQ:       (*Parser).ParseExpressionEq,
			TOKEN_NE:       (*Parser).ParseExpressionNe,
			TOKEN_LE:       (*Parser).ParseExpressionLe,
			TOKEN_GE:       (*Parser).ParseExpressionGe,
			TOKEN_LT:       (*Parser).ParseExpressionLt,
			TOKEN_GT:       (*Parser).ParseExpressionGt,
			TOKEN_EQ_RE:    (*Parser).ParseExpressionEqRe,
			TOKEN_NE_RE:    (*Parser).ParseExpressionNeRe,
			TOKEN_ADD:      (*Parser).ParseExpressionAdd,
			TOKEN_SUB:      (*Parser).ParseExpressionSub,
			TOKEN_MUL:      (*Parser).ParseExpressionMul,
			TOKEN_DIV:      (*Parser).ParseExpressionDiv,
			TOKEN_REM:      (*Parser).ParseExpressionRem,
			TOKEN_LPAREN:   (*Parser).ParseExpressionFunctionCall,
			TOKEN_LBRACKET: (*Parser).ParseExpressionAccessIndex,
			TOKEN_SCOPE:    (*Parser).ParseExpressionAccessScope,
			TOKEN_DOT:      (*Parser).ParseExpressionAccessDot,
			TOKEN_DEREF:    (*Parser).ParseExpressionDeref,
		},
	}

	_, err := self.advanceToken()
	if err != nil {
		return Parser{}, err
	}

	return self, err
}

func (self *Parser) context() *Context {
	return self.lexer.ctx
}

func (self *Parser) advanceToken() (Token, error) {
	current := self.currentToken
	token, err := self.lexer.NextToken()
	if err != nil {
		return token, err
	}
	self.currentToken = token
	return current, nil
}

func (self *Parser) checkCurrent(kind string) bool {
	return self.currentToken.Kind == kind
}

func (self *Parser) expectCurrent(kind string) (Token, error) {
	current := self.currentToken
	if current.Kind != kind {
		return Token{}, ParseError{
			current.Location,
			fmt.Sprintf("expected %s, found %s", quote(kind), quote(current.String())),
		}
	}
	if _, err := self.advanceToken(); err != nil {
		return Token{}, err
	}
	return current, nil
}

func (self *Parser) identifier(name string) *String {
	cached, ok := self.lexer.ctx.identifierCache[name]
	if ok {
		return cached
	}
	self.lexer.ctx.identifierCache[name] = self.lexer.ctx.NewString(name)
	return self.lexer.ctx.identifierCache[name]
}

func (self *Parser) ParseProgram() (*AstProgram, error) {
	location := self.currentToken.Location
	statements := []AstStatement{}
	for !self.checkCurrent(TOKEN_EOF) {
		statement, err := self.ParseStatement()
		if err != nil {
			return &AstProgram{}, err
		}
		statements = append(statements, statement)
	}
	return &AstProgram{location, statements}, nil
}

func (self *Parser) ParseIdentifier() (*AstIdentifier, error) {
	token, err := self.expectCurrent(TOKEN_IDENTIFIER)
	if err != nil {
		return &AstIdentifier{}, err
	}
	return &AstIdentifier{token.Location, self.identifier(token.Literal)}, nil
}

func (self *Parser) ParseExpression() (AstExpression, error) {
	return self.parseExpression(PRECEDENCE_LOWEST)
}

func (self *Parser) parseExpression(precedence int) (AstExpression, error) {
	parseNud, ok := self.parseNudFunctions[self.currentToken.Kind]
	if !ok {
		return nil, ParseError{
			self.currentToken.Location,
			fmt.Sprintf("expected expression, found %v", self.currentToken),
		}
	}
	expression, err := parseNud(self)
	if err != nil {
		return nil, err
	}

	getPrecedence := func(kind string) int {
		precedence, ok := self.precedences[kind]
		if !ok {
			return PRECEDENCE_LOWEST
		}
		return precedence
	}

	for precedence < getPrecedence(self.currentToken.Kind) {
		parseLed, ok := self.parseLedFunctions[self.currentToken.Kind]
		if !ok {
			return expression, nil
		}
		expression, err = parseLed(self, expression)
		if err != nil {
			return nil, err
		}
	}

	return expression, nil
}

func (self *Parser) ParseExpressionIdentifier() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_IDENTIFIER)
	if err != nil {
		return nil, err
	}
	return &AstExpressionIdentifier{token.Location, self.identifier(token.Literal)}, nil
}

func (self *Parser) ParseExpressionTemplate() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_TEMPLATE)
	if err != nil {
		return nil, err
	}
	template, ok := token.data.([]AstExpression)
	if !ok {
		return nil, errors.New("missing template data")
	}
	return &AstExpressionTemplate{token.Location, template}, nil
}

func (self *Parser) ParseExpressionNull() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_NULL)
	if err != nil {
		return nil, err
	}
	return &AstExpressionNull{token.Location}, nil
}

func (self *Parser) ParseExpressionBoolean() (AstExpression, error) {
	if self.checkCurrent(TOKEN_TRUE) {
		token, err := self.expectCurrent(TOKEN_TRUE)
		if err != nil {
			return nil, err
		}
		return &AstExpressionBoolean{token.Location, self.context().NewBoolean(true)}, nil
	}
	if self.checkCurrent(TOKEN_FALSE) {
		token, err := self.expectCurrent(TOKEN_FALSE)
		if err != nil {
			return nil, err
		}
		return &AstExpressionBoolean{token.Location, self.context().NewBoolean(false)}, nil
	}
	return nil, ParseError{
		self.currentToken.Location,
		fmt.Sprintf("expected boolean, found %v", self.currentToken),
	}
}

func (self *Parser) ParseExpressionNumber() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_NUMBER)
	if err != nil {
		return nil, ParseError{
			self.currentToken.Location,
			fmt.Sprintf("expected number, found %v", self.currentToken),
		}
	}
	value, ok := token.data.(*Number)
	if !ok {
		return nil, errors.New("missing number token data")
	}
	return &AstExpressionNumber{token.Location, value}, nil
}

func (self *Parser) ParseExpressionString() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_STRING)
	if err != nil {
		return nil, ParseError{
			self.currentToken.Location,
			fmt.Sprintf("expected string, found %v", self.currentToken),
		}
	}
	value, ok := token.data.(*String)
	if !ok {
		return nil, errors.New("missing string token data")
	}
	return &AstExpressionString{token.Location, value}, nil
}

func (self *Parser) ParseExpressionRegexp() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_REGEXP)
	if err != nil {
		return nil, ParseError{
			self.currentToken.Location,
			fmt.Sprintf("expected regexp, found %v", self.currentToken),
		}
	}
	value, ok := token.data.(*Regexp)
	if !ok {
		return nil, errors.New("missing regexp token data")
	}
	return &AstExpressionRegexp{token.Location, value}, nil
}

func (self *Parser) ParseExpressionRegexpGroup() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_REGEXP_GROUP)
	if err != nil {
		return nil, ParseError{
			self.currentToken.Location,
			fmt.Sprintf("expected regexp group, found %v", self.currentToken),
		}
	}
	group, ok := token.data.(int)
	if !ok {
		return nil, errors.New("missing regexp group token data")
	}
	return &AstExpressionRegexpGroup{token.Location, group}, nil
}

func (self *Parser) ParseExpressionVector() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_LBRACKET)
	if err != nil {
		return nil, err
	}
	location := token.Location

	elements := []AstExpression{}
	for !self.checkCurrent(TOKEN_RBRACKET) {
		if len(elements) != 0 {
			if _, err := self.expectCurrent(TOKEN_COMMA); err != nil {
				return nil, err
			}
		}
		if self.checkCurrent(TOKEN_RBRACKET) {
			break
		}

		expression, err := self.ParseExpression()
		if err != nil {
			return nil, err
		}
		elements = append(elements, expression)
	}

	if _, err := self.expectCurrent(TOKEN_RBRACKET); err != nil {
		return nil, err
	}

	return &AstExpressionVector{location, elements}, nil
}

func (self *Parser) ParseExpressionMapOrSet() (AstExpression, error) {
	var mapOrSet string = "UNKNOWN"
	var location *SourceLocation
	if self.checkCurrent(TOKEN_MAP) {
		mapOrSet = TOKEN_MAP
		location = self.currentToken.Location
		_, err := self.advanceToken()
		if err != nil {
			return nil, err
		}
		_, err = self.expectCurrent(TOKEN_LBRACE)
		if err != nil {
			return nil, err
		}
	} else if self.checkCurrent(TOKEN_SET) {
		mapOrSet = TOKEN_SET
		location = self.currentToken.Location
		_, err := self.advanceToken()
		if err != nil {
			return nil, err
		}
		_, err = self.expectCurrent(TOKEN_LBRACE)
		if err != nil {
			return nil, err
		}
	} else {
		token, err := self.expectCurrent(TOKEN_LBRACE)
		if err != nil {
			return nil, err
		}
		location = token.Location
	}

	var mapElements []AstMapPair
	var setElements []AstExpression
	for !self.checkCurrent(TOKEN_RBRACE) {
		if len(mapElements) != 0 || len(setElements) != 0 {
			if _, err := self.expectCurrent(TOKEN_COMMA); err != nil {
				return nil, err
			}
		}
		if self.checkCurrent(TOKEN_RBRACE) {
			break
		}

		var expression AstExpression = nil
		var identifier *AstExpressionIdentifier = nil
		if self.checkCurrent(TOKEN_DOT) {
			if mapOrSet == "UNKNOWN" {
				mapOrSet = TOKEN_MAP
			} else if mapOrSet == TOKEN_SET {
				return nil, ParseError{
					Location: location,
					why:      fmt.Sprintf("expected expression, found %s", self.currentToken.Kind),
				}
			}
			_, err := self.expectCurrent(TOKEN_DOT)
			if err != nil {
				return nil, err
			}
			expression, err = self.ParseExpressionIdentifier()
			if err != nil {
				return nil, err
			}
			identifier = expression.(*AstExpressionIdentifier)
			expression = &AstExpressionString{identifier.Location, identifier.Name}
		} else {
			element, err := self.ParseExpression()
			if err != nil {
				return nil, err
			}
			expression = element
		}

		if mapOrSet == "UNKNOWN" {
			if self.checkCurrent(TOKEN_COLON) || self.checkCurrent(TOKEN_ASSIGN) {
				mapOrSet = TOKEN_MAP
			} else {
				mapOrSet = TOKEN_SET
			}
		}

		if mapOrSet == TOKEN_MAP {
			if self.checkCurrent(TOKEN_COLON) {
				if identifier != nil {
					return nil, ParseError{
						Location: location,
						why:      fmt.Sprintf(`expected .%s = VALUE, found .%s: VALUE`, identifier.Name.data, identifier.Name.data),
					}
				}
				_, err := self.expectCurrent(TOKEN_COLON)
				if err != nil {
					return nil, err
				}
			} else if self.checkCurrent(TOKEN_ASSIGN) {
				if identifier == nil {
					return nil, ParseError{
						Location: location,
						why:      `expected "KEY": VALUE, found "KEY" = VALUE`,
					}
				}
				_, err := self.expectCurrent(TOKEN_ASSIGN)
				if err != nil {
					return nil, err
				}
			} else {
				return nil, ParseError{
					Location: location,
					why:      fmt.Sprintf("expected %s or %s, found %s", TOKEN_COLON, TOKEN_ASSIGN, self.currentToken.Kind),
				}
			}

			key := expression
			value, err := self.ParseExpression()
			if err != nil {
				return nil, err
			}
			mapElements = append(mapElements, AstMapPair{key, value})
		} else if mapOrSet == TOKEN_SET {
			setElements = append(setElements, expression)
		}
	}

	if _, err := self.expectCurrent(TOKEN_RBRACE); err != nil {
		return nil, err
	}

	if mapOrSet == TOKEN_MAP {
		result := &AstExpressionMap{location, mapElements}
		updateNamedFunctions(self.lexer.ctx, result, "")
		return result, nil
	}
	if mapOrSet == TOKEN_SET {
		return &AstExpressionSet{location, setElements}, nil
	}
	return nil, ParseError{
		Location: location,
		why:      "ambiguous empty map or set",
	}
}

func (self *Parser) ParseExpressionFunction() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_FUNCTION)
	if err != nil {
		return nil, err
	}
	location := token.Location

	selfByReference := false
	if self.checkCurrent(TOKEN_MKREF) {
		_, err = self.advanceToken()
		if err != nil {
			return nil, err
		}
		selfByReference = true
	}

	_, err = self.expectCurrent(TOKEN_LPAREN)
	if err != nil {
		return nil, err
	}

	parameters := []*AstIdentifier{}
	for !self.checkCurrent(TOKEN_RPAREN) {
		if len(parameters) != 0 {
			if _, err := self.expectCurrent(TOKEN_COMMA); err != nil {
				return nil, err
			}
		}

		identifier, err := self.ParseIdentifier()
		if err != nil {
			return nil, err
		}
		parameters = append(parameters, identifier)
	}

	if _, err := self.expectCurrent(TOKEN_RPAREN); err != nil {
		return nil, err
	}

	body, err := self.ParseBlock()
	if err != nil {
		return nil, err
	}

	for i := range parameters {
		for j := i + 1; j < len(parameters); j++ {
			if parameters[i].Name == parameters[j].Name {
				return nil, ParseError{
					Location: location,
					why:      fmt.Sprintf("duplicate function parameter %s", quote(parameters[i].Name.data)),
				}
			}
		}
	}
	if selfByReference && len(parameters) == 0 {
		return nil, ParseError{
			Location: location,
			why:      "function takes self by reference, but has no parameters",
		}
	}

	return &AstExpressionFunction{location, parameters, body, nil, selfByReference}, nil
}

func (self *Parser) ParseExpressionFreeze() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_FREEZE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	expression, err := self.parseExpression(PRECEDENCE_PREFIX)
	if err != nil {
		return nil, err
	}

	return &AstExpressionFreeze{location, expression}, nil
}

func (self *Parser) ParseExpressionType() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_TYPE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	var extends AstExpression = nil
	if self.checkCurrent(TOKEN_EXTENDS) {
		_, err := self.advanceToken()
		if err != nil {
			return nil, err
		}
		extends, err = self.ParseExpression()
		if err != nil {
			return nil, err
		}
	}

	expression, err := self.parseExpression(PRECEDENCE_PREFIX)
	if err != nil {
		return nil, err
	}

	name := "anonymous type"
	if location != nil {
		name = fmt.Sprintf("type@[%s, line %v]", location.File, location.Line)
	}

	return &AstExpressionType{location, name, extends, expression}, nil
}

func (self *Parser) ParseExpressionNew() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_NEW)
	if err != nil {
		return nil, err
	}
	location := token.Location

	meta, err := self.parseExpression(PRECEDENCE_PREFIX)
	if err != nil {
		return nil, err
	}

	expression, err := self.parseExpression(PRECEDENCE_PREFIX)
	if err != nil {
		return nil, err
	}

	return &AstExpressionNew{location, meta, expression}, nil
}

func (self *Parser) ParseExpressionGrouped() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_LPAREN)
	if err != nil {
		return nil, err
	}
	location := token.Location

	expression, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}

	_, err = self.expectCurrent(TOKEN_RPAREN)
	if err != nil {
		return nil, err
	}

	return &AstExpressionGrouped{location, expression}, nil
}

func (self *Parser) ParseExpressionPositive() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_ADD)
	if err != nil {
		return nil, err
	}
	location := token.Location

	expression, err := self.parseExpression(PRECEDENCE_PREFIX)
	if err != nil {
		return nil, err
	}

	return &AstExpressionPositive{location, expression}, nil
}

func (self *Parser) ParseExpressionNegative() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_SUB)
	if err != nil {
		return nil, err
	}
	location := token.Location

	expression, err := self.parseExpression(PRECEDENCE_PREFIX)
	if err != nil {
		return nil, err
	}

	return &AstExpressionNegative{location, expression}, nil
}

func (self *Parser) ParseExpressionNot() (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_NOT)
	if err != nil {
		return nil, err
	}
	location := token.Location

	expression, err := self.parseExpression(PRECEDENCE_PREFIX)
	if err != nil {
		return nil, err
	}

	return &AstExpressionNot{location, expression}, nil
}

func (self *Parser) ParseExpressionAnd(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_AND)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_AND])
	if err != nil {
		return nil, err
	}

	return &AstExpressionAnd{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionOr(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_OR)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_OR])
	if err != nil {
		return nil, err
	}

	return &AstExpressionOr{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionEq(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_EQ)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_EQ])
	if err != nil {
		return nil, err
	}

	return &AstExpressionEq{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionNe(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_NE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_NE])
	if err != nil {
		return nil, err
	}

	return &AstExpressionNe{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionLe(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_LE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_LE])
	if err != nil {
		return nil, err
	}

	return &AstExpressionLe{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionGe(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_GE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_GE])
	if err != nil {
		return nil, err
	}

	return &AstExpressionGe{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionLt(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_LT)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_LT])
	if err != nil {
		return nil, err
	}

	return &AstExpressionLt{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionGt(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_GT)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_GT])
	if err != nil {
		return nil, err
	}

	return &AstExpressionGt{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionEqRe(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_EQ_RE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_EQ_RE])
	if err != nil {
		return nil, err
	}

	return &AstExpressionEqRe{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionNeRe(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_NE_RE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_NE_RE])
	if err != nil {
		return nil, err
	}

	return &AstExpressionNeRe{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionAdd(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_ADD)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_ADD])
	if err != nil {
		return nil, err
	}

	return &AstExpressionAdd{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionSub(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_SUB)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_SUB])
	if err != nil {
		return nil, err
	}

	return &AstExpressionSub{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionMul(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_MUL)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_MUL])
	if err != nil {
		return nil, err
	}

	return &AstExpressionMul{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionDiv(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_DIV)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_DIV])
	if err != nil {
		return nil, err
	}

	return &AstExpressionDiv{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionRem(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_REM)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.parseExpression(self.precedences[TOKEN_REM])
	if err != nil {
		return nil, err
	}

	return &AstExpressionRem{location, lhs, rhs}, nil
}

func (self *Parser) ParseExpressionFunctionCall(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_LPAREN)
	if err != nil {
		return nil, err
	}
	location := token.Location

	arguments := []AstExpression{}
	for !self.checkCurrent(TOKEN_RPAREN) {
		if len(arguments) != 0 {
			if _, err := self.expectCurrent(TOKEN_COMMA); err != nil {
				return nil, err
			}
		}
		if self.checkCurrent(TOKEN_RPAREN) {
			break
		}

		expression, err := self.ParseExpression()
		if err != nil {
			return nil, err
		}
		if self.checkCurrent(TOKEN_MKREF) {
			token, err = self.advanceToken()
			if err != nil {
				return nil, err
			}
			expression = &AstExpressionMkref{token.Location, expression}
		}
		arguments = append(arguments, expression)
	}

	if _, err := self.expectCurrent(TOKEN_RPAREN); err != nil {
		return nil, err
	}

	return &AstExpressionFunctionCall{location, lhs, arguments}, nil
}

func (self *Parser) ParseExpressionAccessIndex(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_LBRACKET)
	if err != nil {
		return nil, err
	}
	field, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}
	_, err = self.expectCurrent(TOKEN_RBRACKET)
	if err != nil {
		return nil, err
	}
	return &AstExpressionAccessIndex{token.Location, lhs, field}, nil
}

func (self *Parser) ParseExpressionAccessScope(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_SCOPE)
	if err != nil {
		return nil, err
	}
	field, err := self.ParseIdentifier()
	if err != nil {
		return nil, err
	}
	return &AstExpressionAccessScope{token.Location, lhs, field}, nil
}

func (self *Parser) ParseExpressionAccessDot(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_DOT)
	if err != nil {
		return nil, err
	}
	field, err := self.ParseIdentifier()
	if err != nil {
		return nil, err
	}
	return &AstExpressionAccessDot{token.Location, lhs, field}, nil
}

func (self *Parser) ParseExpressionDeref(lhs AstExpression) (AstExpression, error) {
	token, err := self.expectCurrent(TOKEN_DEREF)
	if err != nil {
		return nil, err
	}
	return &AstExpressionDeref{token.Location, lhs}, nil
}

func (self *Parser) ParseBlock() (*AstBlock, error) {
	token, err := self.expectCurrent(TOKEN_LBRACE)
	if err != nil {
		return &AstBlock{}, err
	}

	statements := []AstStatement{}
	for !self.checkCurrent(TOKEN_RBRACE) {
		statement, err := self.ParseStatement()
		if err != nil {
			return &AstBlock{}, err
		}
		statements = append(statements, statement)
	}

	_, err = self.expectCurrent(TOKEN_RBRACE)
	if err != nil {
		return &AstBlock{}, err
	}

	return &AstBlock{token.Location, statements}, nil
}

func (self *Parser) ParseStatement() (AstStatement, error) {
	if self.checkCurrent(TOKEN_LET) {
		return self.ParseStatementLet()
	}

	if self.checkCurrent(TOKEN_IF) {
		return self.ParseStatementIfElifElse()
	}

	if self.checkCurrent(TOKEN_FOR) {
		return self.ParseStatementFor()
	}

	if self.checkCurrent(TOKEN_WHILE) {
		return self.ParseStatementWhile()
	}

	if self.checkCurrent(TOKEN_BREAK) {
		return self.ParseStatementBreak()
	}

	if self.checkCurrent(TOKEN_CONTINUE) {
		return self.ParseStatementContinue()
	}

	if self.checkCurrent(TOKEN_TRY) {
		return self.ParseStatementTry()
	}

	if self.checkCurrent(TOKEN_ERROR) {
		return self.ParseStatementError()
	}

	if self.checkCurrent(TOKEN_RETURN) {
		return self.ParseStatementReturn()
	}

	return self.ParseStatementExpressionOrAssignment()
}

func (self *Parser) ParseStatementLet() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_LET)
	if err != nil {
		return nil, err
	}
	location := token.Location

	identifier, err := self.ParseIdentifier()
	if err != nil {
		return nil, err
	}

	_, err = self.expectCurrent(TOKEN_ASSIGN)
	if err != nil {
		return nil, err
	}

	expression, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}

	_, err = self.expectCurrent(TOKEN_SEMICOLON)
	if err != nil {
		return nil, err
	}

	if astExpressionFunction, ok := expression.(*AstExpressionFunction); ok {
		astExpressionFunction.Name = identifier.Name
	} else if astExpressionType, ok := expression.(*AstExpressionType); ok {
		astExpressionType.Name = identifier.Name.data
		if astExpressionTypeExpressionMap, ok := astExpressionType.Expression.(*AstExpressionMap); ok {
			updateNamedFunctions(self.lexer.ctx, astExpressionTypeExpressionMap, identifier.Name.data+TOKEN_SCOPE)
		}
	} else if astExpressionMap, ok := expression.(*AstExpressionMap); ok {
		updateNamedFunctions(self.lexer.ctx, astExpressionMap, identifier.Name.data+TOKEN_SCOPE)
	}

	return &AstStatementLet{location, identifier, expression}, nil
}

func (self *Parser) ParseStatementIfElifElse() (AstStatement, error) {
	if !self.checkCurrent(TOKEN_IF) {
		_, err := self.expectCurrent(TOKEN_IF)
		if err != nil {
			return nil, err
		}
	}
	location := self.currentToken.Location

	parseConditional := func() (*AstConditional, error) {
		token, err := self.advanceToken()
		if err != nil {
			return &AstConditional{}, err
		}
		location := token.Location

		condition, err := self.ParseExpression()
		if err != nil {
			return &AstConditional{}, err
		}

		body, err := self.ParseBlock()
		if err != nil {
			return &AstConditional{}, err
		}

		return &AstConditional{location, condition, body}, nil
	}

	conditionals := []*AstConditional{}
	for {
		if len(conditionals) == 0 && self.checkCurrent(TOKEN_IF) {
			conditional, err := parseConditional()
			if err != nil {
				return nil, err
			}
			conditionals = append(conditionals, conditional)
			continue
		}

		if len(conditionals) != 0 && self.checkCurrent(TOKEN_ELIF) {
			conditional, err := parseConditional()
			if err != nil {
				return nil, err
			}
			conditionals = append(conditionals, conditional)
			continue
		}

		break
	}

	var elseBlock *AstBlock = nil
	if self.checkCurrent(TOKEN_ELSE) {
		_, err := self.expectCurrent(TOKEN_ELSE)
		if err != nil {
			return nil, err
		}

		block, err := self.ParseBlock()
		if err != nil {
			return nil, err
		}
		elseBlock = block
	}

	return &AstStatementIfElifElse{location, conditionals, elseBlock}, nil
}

func (self *Parser) ParseStatementFor() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_FOR)
	if err != nil {
		return nil, err
	}
	location := token.Location

	identifierK, err := self.ParseIdentifier()
	if err != nil {
		return nil, err
	}
	kIsReference := false
	vIsReference := false

	if self.checkCurrent(TOKEN_MKREF) {
		_, err := self.expectCurrent(TOKEN_MKREF)
		if err != nil {
			return nil, err
		}
		kIsReference = true
	}

	var identifierV *AstIdentifier = nil
	if self.checkCurrent(TOKEN_COMMA) {
		_, err := self.expectCurrent(TOKEN_COMMA)
		if err != nil {
			return nil, err
		}

		identifier, err := self.ParseIdentifier()
		if err != nil {
			return nil, err
		}
		identifierV = identifier

		if self.checkCurrent(TOKEN_MKREF) {
			_, err := self.expectCurrent(TOKEN_MKREF)
			if err != nil {
				return nil, err
			}
			vIsReference = true
		}
	}

	_, err = self.expectCurrent(TOKEN_IN)
	if err != nil {
		return nil, err
	}

	collection, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}

	block, err := self.ParseBlock()
	if err != nil {
		return nil, err
	}

	if identifierV != nil && identifierK.Name.data == identifierV.Name.data {
		return nil, ParseError{
			Location: location,
			why:      fmt.Sprintf("duplicate iterator name %s", quote(identifierK.Name.data)),
		}
	}

	return &AstStatementFor{location, identifierK, identifierV, kIsReference, vIsReference, collection, block}, nil
}

func (self *Parser) ParseStatementWhile() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_WHILE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	expression, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}

	block, err := self.ParseBlock()
	if err != nil {
		return nil, err
	}

	return &AstStatementWhile{location, expression, block}, nil
}

func (self *Parser) ParseStatementBreak() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_BREAK)
	if err != nil {
		return nil, err
	}
	location := token.Location

	_, err = self.expectCurrent(TOKEN_SEMICOLON)
	if err != nil {
		return nil, err
	}

	return &AstStatementBreak{location}, nil
}

func (self *Parser) ParseStatementContinue() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_CONTINUE)
	if err != nil {
		return nil, err
	}
	location := token.Location

	_, err = self.expectCurrent(TOKEN_SEMICOLON)
	if err != nil {
		return nil, err
	}

	return &AstStatementContinue{location}, nil
}

func (self *Parser) ParseStatementTry() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_TRY)
	if err != nil {
		return nil, err
	}
	location := token.Location

	tryBlock, err := self.ParseBlock()
	if err != nil {
		return nil, err
	}

	if _, err := self.expectCurrent(TOKEN_CATCH); err != nil {
		return nil, err
	}

	var catchIdentifier *AstIdentifier = nil
	if self.checkCurrent(TOKEN_IDENTIFIER) {
		identifier, err := self.ParseIdentifier()
		if err != nil {
			return nil, err
		}
		catchIdentifier = identifier
	}

	catchBlock, err := self.ParseBlock()
	if err != nil {
		return nil, err
	}

	return &AstStatementTry{location, tryBlock, catchIdentifier, catchBlock}, nil
}

func (self *Parser) ParseStatementError() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_ERROR)
	if err != nil {
		return nil, err
	}
	location := token.Location

	expression, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}

	_, err = self.expectCurrent(TOKEN_SEMICOLON)
	if err != nil {
		return nil, err
	}

	return &AstStatementError{location, expression}, nil
}

func (self *Parser) ParseStatementReturn() (AstStatement, error) {
	token, err := self.expectCurrent(TOKEN_RETURN)
	if err != nil {
		return nil, err
	}
	location := token.Location

	var expression AstExpression = nil
	if !self.checkCurrent(TOKEN_SEMICOLON) {
		expr, err := self.ParseExpression()
		if err != nil {
			return nil, err
		}
		expression = expr
	}

	_, err = self.expectCurrent(TOKEN_SEMICOLON)
	if err != nil {
		return nil, err
	}

	return &AstStatementReturn{location, expression}, nil
}

func (self *Parser) ParseStatementExpressionOrAssignment() (AstStatement, error) {
	expression, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}

	if !self.checkCurrent(TOKEN_ASSIGN) {
		_, err = self.expectCurrent(TOKEN_SEMICOLON)
		if err != nil {
			return nil, err
		}

		return &AstStatementExpression{expression.ExpressionLocation(), expression}, nil
	}

	token, err := self.expectCurrent(TOKEN_ASSIGN)
	if err != nil {
		return nil, err
	}
	location := token.Location

	rhs, err := self.ParseExpression()
	if err != nil {
		return nil, err
	}

	_, err = self.expectCurrent(TOKEN_SEMICOLON)
	if err != nil {
		return nil, err
	}

	return &AstStatementAssignment{location, expression, rhs}, nil
}

// Invoke a callable function, either a *Function or *Builtin value.
func Call(ctx *Context, location *SourceLocation, callable Value, arguments []Value) (Value, error) {
	copied := make([]Value, len(arguments))
	for i, argument := range arguments {
		copied[i] = argument.Copy()
	}
	return call(ctx, location, callable, copied)
}

// Invoke a callable function, either a *Function or *Builtin value, with the
// requirement that every argument passed in the arguments slice MUST be a
// freshly copied or moved value. Arguments will automatically have their uses
// unmarked when control returns successfully from the function invocation.
func call(ctx *Context, location *SourceLocation, callable Value, arguments []Value) (Value, error) {
	ctx.callDepth += 1
	defer func() { ctx.callDepth -= 1 }()
	// A relatively shallow function call depth is used in order to make error
	// traces resulting from recursive stack overflow somewhat digestible, and
	// to gently encourage the use of iteration over recursion given that
	// Mellifera does *not* perform any form of tail call optimization.
	MAX_CALL_DEPTH := 4096
	if ctx.callDepth > MAX_CALL_DEPTH {
		return nil, NewError(
			location,
			ctx.NewStringf("exceeded maximum function call depth of %v", MAX_CALL_DEPTH),
		)
	}

	if len(arguments) > 0 && callableSelfIsPassedByReference(callable) {
		if _, ok := arguments[0].(*Reference); !ok {
			return nil, NewError(
				location,
				ctx.NewStringf("invalid function self argument (expected reference, received %v)", arguments[0].Typename()),
			)
		}
	}

	if function, ok := callable.(*Function); ok {
		if len(arguments) != len(function.ast.Parameters) {
			return nil, NewError(
				location,
				ctx.NewStringf("invalid function argument count (expected %v, received %v)", len(function.ast.Parameters), len(arguments)),
			)
		}

		env := NewEnvironment(function.env)
		for i, parameter := range function.ast.Parameters {
			env.letWithLocation(parameter.Name.data, arguments[i], parameter.Location)
		}

		result, err := function.ast.Body.Eval(ctx, env)
		envHeld := env.held
		env.tryReuse()
		if err != nil {
			if e, ok := err.(Error); ok {
				e.Trace = append(e.Trace, TraceElement{location, function.String()})
				return nil, e
			}
			return nil, err
		}

		// Arguments can be safely considered dead as long as the callee
		// environment was not closed-over by a newly-created function.
		if !envHeld {
			for _, argument := range arguments {
				unmarkUsed(argument)
			}
		}

		if result.Kind == ControlFlowReturn {
			return result.Value, nil
		}
		if result.Kind == ControlFlowBreak {
			return nil, NewError(
				result.Location,
				ctx.NewString("attempted to break outside of a loop"),
			)
		}
		if result.Kind == ControlFlowContinue {
			return nil, NewError(
				result.Location,
				ctx.NewString("attempted to continue outside of a loop"),
			)
		}

		return ctx.NewNull(), nil
	}

	if builtin, ok := callable.(*Builtin); ok {
		if err := typeCheckArguments(builtin.types, arguments); err != nil {
			e := NewError(
				nil,
				ctx.NewString(err.Error()),
			)
			e.Trace = append(e.Trace, TraceElement{location, builtin.String()})
			return nil, e
		}
		result, err := builtin.impl(ctx, arguments)
		if err != nil {
			if e, ok := err.(Error); ok {
				e.Trace = append(e.Trace, TraceElement{location, builtin.String()})
				return nil, e
			}
			return nil, err
		}
		// Built-in functions do not produce values that close-over their
		// environment, so it is always safe to unmark built-in arguments.
		for _, argument := range arguments {
			unmarkUsed(argument)
		}
		return result, nil
	}

	return nil, NewError(
		location,
		ctx.NewStringf("attempted to call non-function type %s with value %v", callable.Typename(), callable),
	)
}

// Invoke a callable function, either a *Function or *Builtin value, and strip
// internal trace elements on error. Used to invoke built-in functions created
// with Context.NewValueFromSource() and Context.NewValueFromSourceOrPanic() in
// a way that hides the internal source of those functions.
func CallBuiltinFromSource(ctx *Context, function Value, arguments []Value) (Value, error) {
	result, err := Call(ctx, nil, function, arguments)
	if err != nil {
		if e, ok := err.(Error); ok {
			e.Trace = nil
			return nil, e
		}
	}
	return result, err
}

const (
	ANY       = "any"
	NULL      = "null"
	BOOLEAN   = "boolean"
	NUMBER    = "number"
	STRING    = "string"
	REGEXP    = "regexp"
	VECTOR    = "vector"
	MAP       = "map"
	SET       = "set"
	REFERENCE = "reference"
	CALLABLE  = "callable"
	EXTERNAL  = "external"
)

type Type struct {
	Kind string
	Base *Type
}

func (self Type) String() string {
	if self.Kind == REFERENCE && self.Base != nil {
		return fmt.Sprintf("reference to %s", self.Base.String())
	}
	return self.Kind
}

func TVal(kind string) Type {
	return Type{kind, nil}
}

func TRef(base Type) Type {
	return Type{REFERENCE, &base}
}

func typeCheckArgument(index int, expected Type, received Value) error {
	switch expected.Kind {
	case ANY:
		return nil
	case NULL:
		if _, ok := received.(*Null); ok {
			return nil
		}
	case BOOLEAN:
		if _, ok := received.(*Boolean); ok {
			return nil
		}
	case NUMBER:
		if _, ok := received.(*Number); ok {
			return nil
		}
	case STRING:
		if _, ok := received.(*String); ok {
			return nil
		}
	case REGEXP:
		if _, ok := received.(*Regexp); ok {
			return nil
		}
	case VECTOR:
		if _, ok := received.(*Vector); ok {
			return nil
		}
	case MAP:
		if _, ok := received.(*Map); ok {
			return nil
		}
	case SET:
		if _, ok := received.(*Set); ok {
			return nil
		}
	case REFERENCE:
		reference, ok := received.(*Reference)
		if !ok {
			break
		}
		if expected.Base == nil {
			return nil // No required base type.
		}
		if err := typeCheckArgument(index, *expected.Base, reference.data); err != nil {
			return fmt.Errorf("expected reference to %s value for argument %v, received reference to %s", expected.Base, index+1, reference.data.Typename())
		}
		return nil
	case CALLABLE:
		if _, ok := received.(*Function); ok {
			return nil
		}
		if _, ok := received.(*Builtin); ok {
			return nil
		}
	case EXTERNAL:
		if _, ok := received.(*External); ok {
			return nil
		}
	}
	return fmt.Errorf("expected %s value for argument %v, received %s", expected, index+1, received.Typename())
}

func typeCheckArguments(types []Type, arguments []Value) error {
	if len(types) != len(arguments) {
		return fmt.Errorf("invalid function argument count (expected %v, received %v)", len(types), len(arguments))
	}

	for i := range types {
		if err := typeCheckArgument(i, types[i], arguments[i]); err != nil {
			return err
		}
	}

	return nil
}

const _ITERATOR_SOURCE = `
let iterator = type {
    .eoi = function() {
        error null; # end-of-iteration
    },
    .next = function.&(self) {
        error "unimplemented iterator::next";
    },
    .count = function(self) {
        let count = 0;
        for _ in self {
            count = count + 1;
        }
        return count;
    },
    .contains = function(self, value) {
        for x in self {
            if x == value {
                return true;
            }
        }
        return false;
    },
    .any = function(self, func) {
        for x in self {
            let result = func(x);
            if not ty::is_boolean(result) {
                error $"expected function {func} to return a boolean (received {typename(result)} {repr(result)})";
            }
            if result {
                return true;
            }
        }
        return false;
    },
    .all = function(self, func) {
        for x in self {
            let result = func(x);
            if not ty::is_boolean(result) {
                error $"expected function {func} to return a boolean (received {typename(result)} {repr(result)})";
            }
            if not result {
                return false;
            }
        }
        return true;
    },
    .map = function(self, func) {
        let map_iterator = type extends iterator {
            .next = function.&(self) {
                return func(self.base.next());
            },
        };
        return new map_iterator {
            .base = self,
        };
    },
    .filter = function(self, func) {
        let filter_iterator = type extends iterator {
            .next = function.&(self) {
                while true {
                    let current = self.base.next();
                    let result = func(current);
                    if not ty::is_boolean(result) {
                        error $"expected function {func} to return a boolean (received {typename(result)} {repr(result)})";
                    }
                    if result {
                        return current;
                    }
                }
            },
        };
        return new filter_iterator {
            .base = self,
        };
    },
    .reduce = function(self, func) {
        let accumulator = null;
        let has_element = false;
        for x in self {
            if not has_element {
                accumulator = x;
                has_element = true;
                continue;
            }
            accumulator = func(accumulator, x);
        }
        if not has_element {
            error "attempted iterator::reduce on an exhausted iterator";
        }
        return accumulator;
    },
    .fold = function(self, accumulator, func) {
        for x in self {
            accumulator = func(accumulator, x);
        }
        return accumulator;
    },
    .into_iterator = function(self) {
        return self;
    },
    .into_vector = function(self) {
        return vector::init(self);
    },
    .into_map = function(self) {
        return map::init(self);
    },
    .into_set = function(self) {
        return set::init(self);
    },
};
return iterator;
`

func BuiltinBooleanInit(ctx *Context) Value {
	return ctx.NewBuiltin("boolean::init", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		if x, ok := arguments[0].(*Boolean); ok {
			return ctx.NewBoolean(x.data), nil
		}
		if x, ok := arguments[0].(*Number); ok {
			return ctx.NewBoolean(!(math.IsNaN(x.data) || x.data == 0.0)), nil
		}
		if x, ok := arguments[0].(*String); ok && x.data == "true" {
			return ctx.NewBoolean(true), nil
		}
		if x, ok := arguments[0].(*String); ok && x.data == "false" {
			return ctx.NewBoolean(false), nil
		}
		return nil, NewError(nil, ctx.NewStringf("cannot convert value %v to boolean", arguments[0]))
	})
}

func BuiltinNumberInit(ctx *Context) Value {
	return ctx.NewBuiltin("number::init", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		if x, ok := arguments[0].(*Number); ok {
			return ctx.NewNumber(x.data), nil
		}
		if x, ok := arguments[0].(*Boolean); ok && x.data {
			return ctx.NewNumber(1.0), nil
		}
		if x, ok := arguments[0].(*Boolean); ok && !x.data {
			return ctx.NewNumber(0.0), nil
		}
		if x, ok := arguments[0].(*String); ok {
			data := x.data
			sign := +1 // implicitly positive
			if strings.HasPrefix(x.data, "+") {
				sign = +1 // explicitly positive
				data = data[1:]
			} else if strings.HasPrefix(x.data, "-") {
				sign = -1 // explicitly negative
				data = data[1:]
			}

			if data == "Inf" {
				return ctx.NewNumber(math.Inf(sign)), nil
			}
			if data == "NaN" {
				return ctx.NewNumber(math.NaN()), nil
			}

			if reIntegerBinFullmatch.MatchString(data) {
				parsed, err := strconv.ParseInt(data, 0, 64)
				if err != nil {
					if errors.Is(err, strconv.ErrRange) {
						return nil, NewError(nil, ctx.NewStringf("binary integer %s is outside the safe integer range", data))
					}
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				if parsed < MIN_SAFE_INTEGER || parsed > MAX_SAFE_INTEGER {
					return nil, NewError(nil, ctx.NewStringf("binary integer %s is outside the safe integer range", data))
				}
				return ctx.NewNumber(float64(sign) * float64(parsed)), nil
			}
			if reIntegerOctFullmatch.MatchString(data) {
				parsed, err := strconv.ParseInt(data, 0, 64)
				if err != nil {
					if errors.Is(err, strconv.ErrRange) {
						return nil, NewError(nil, ctx.NewStringf("octal integer %s is outside the safe integer range", data))
					}
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				if parsed < MIN_SAFE_INTEGER || parsed > MAX_SAFE_INTEGER {
					return nil, NewError(nil, ctx.NewStringf("octal integer %s is outside the safe integer range", data))
				}
				return ctx.NewNumber(float64(sign) * float64(parsed)), nil
			}
			if reIntegerHexFullmatch.MatchString(data) {
				parsed, err := strconv.ParseInt(data, 0, 64)
				if err != nil {
					if errors.Is(err, strconv.ErrRange) {
						return nil, NewError(nil, ctx.NewStringf("hexadecimal integer %s is outside the safe integer range", data))
					}
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				if parsed < MIN_SAFE_INTEGER || parsed > MAX_SAFE_INTEGER {
					return nil, NewError(nil, ctx.NewStringf("hexadecimal integer %s is outside the safe integer range", data))
				}
				return ctx.NewNumber(float64(sign) * float64(parsed)), nil
			}
			if reNumberDecFullmatch.MatchString(data) {
				parsed, err := strconv.ParseFloat(data, 64)
				if err != nil {
					if errors.Is(err, strconv.ErrRange) {
						// From https://pkg.go.dev/strconv#ParseFloat:
						//
						// > If s is syntactically well-formed but is more than
						// > 1/2 ULP away from the largest floating point
						// > number of the given size, ParseFloat returns f =
						// > ±Inf, err.Err = ErrRange.
						//
						// Mellifera chooses to accept this parsing as ±Inf
						// without error.
						return ctx.NewNumber(float64(sign) * parsed), nil
					}
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				return ctx.NewNumber(float64(sign) * parsed), nil
			}
		}
		return nil, NewError(nil, ctx.NewStringf("cannot convert value %v to number", arguments[0]))
	})
}

func BuiltinNumberIsNan(ctx *Context) Value {
	return ctx.NewBuiltin("number::is_nan", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		return ctx.NewBoolean(math.IsNaN(self.data)), nil
	})
}

func BuiltinNumberIsInf(ctx *Context) Value {
	return ctx.NewBuiltin("number::is_inf", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		return ctx.NewBoolean(math.IsInf(self.data, 0)), nil
	})
}

func BuiltinNumberIsFinite(ctx *Context) Value {
	return ctx.NewBuiltin("number::is_finite", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		return ctx.NewBoolean(!math.IsInf(self.data, 0) && !math.IsNaN(self.data)), nil
	})
}

func BuiltinNumberIsInteger(ctx *Context) Value {
	return ctx.NewBuiltin("number::is_integer", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		if math.IsInf(self.data, 0) || math.IsNaN(self.data) {
			return ctx.NewBoolean(false), nil
		}

		return ctx.NewBoolean(math.Trunc(self.data) == self.data), nil
	})
}

func roundWithPrecision(x float64, precision uint) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	factor := math.Pow(10, float64(precision))
	rounded := math.Round(x*factor) / factor
	if rounded == 0 {
		// Normalize +0 and -0 as +0.
		rounded = +0
	}
	return rounded
}

func BuiltinNumberFormat(ctx *Context) Value {
	// $1 sign (+): Always show sign.
	// $2 altf (#): Alternate form => 0b for binary, 0o for octal, 0x for hex
	//              with base x, and 0x for hex with base X.
	// $3 zero (0): Pad with zeros up to the provided width.
	// $4 wstr (width): Minimum total width of the output string.
	// $5 prec (precision): Number of displayed digits after the decimal point.
	// $6 base (fdboxX): Digit base => b for binary, o for octal, x for hex
	//                   (lowercase digits), X for hex (uppercase digits), d for
	//                   decimal integer, f for decimal float.
	formatString := `^(\+)?(#)?(0)?(\d*)(\.\d+)?([fdboxX])$`
	formatRegexp := regexp.MustCompile(formatString)
	// Expected format used for error messages, matching the general shape of
	// the actual format string, but without the captures and anchors visible.
	expected := `\+?#?0?\d*(\.\d+)?[fdboxX]`
	MAX_PRECISION := 1074

	return ctx.NewBuiltin("number::format", []Type{TVal(NUMBER), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)
		format := arguments[1].(*String)

		matches := formatRegexp.FindStringSubmatch(format.data)
		if matches == nil {
			return nil, NewError(nil, ctx.NewStringf("expected format string matching %s, received %v", expected, format))
		}

		sign := matches[1]
		altf := matches[2]
		zero := matches[3]
		wstr := matches[4]
		prec := matches[5]
		base := matches[6]

		switch base {
		case "b", "o", "x", "X":
			if prec != "" {
				var ifmt string
				if base == "b" {
					ifmt = "binary"
				} else if base == "o" {
					ifmt = "octal"
				} else {
					ifmt = "hexadecimal"
				}
				return nil, NewError(nil, ctx.NewStringf("precision specifier not supported for %s integer format, received %v", ifmt, format))
			}
			integer, err := ValueAsSafeInteger(self)
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			if altf != "" && base == "o" {
				// Go's printf-family of functions use the prefix 0 for octal
				// numbers formatted with the %o specifier. Instead, specify a
				// base of %O, which uses the 0o prefix.
				base = "O"
			}
			if altf != "" && zero != "" && wstr != "" {
				// For some reason, Go's printf-family of functions exclude the
				// 0b/0o/0x/0X prefix from the width when zero-padding. Reduce
				// the width by 2 so that the actual minimum output width
				// matches the requested minimum output width.
				n, err := strconv.Atoi(wstr)
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				n -= 2
				if n < 0 {
					n = 0
				}
				wstr = strconv.Itoa(n)
			}
			if base == "O" {
				// Adjust so 0o{digits} does not have an extra leading 0 digit.
				altf = ""
			}
			fmtStr := "%" + sign + altf + zero + wstr + base
			formatted := fmt.Sprintf(fmtStr, integer)
			// Replace 0XDIGITS with 0xDIGITS.
			return ctx.NewString(strings.ReplaceAll(formatted, "X", "x")), nil
		case "d":
			if altf != "" {
				return nil, NewError(nil, ctx.NewStringf("# flag not supported for decimal integer format, received %v", format))
			}
			if prec != "" {
				return nil, NewError(nil, ctx.NewStringf("precision specifier not supported for decimal integer format, received %v", format))
			}
			integer, err := ValueAsSafeInteger(self)
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			fmtStr := "%" + sign + zero + wstr + "d"
			return ctx.NewString(fmt.Sprintf(fmtStr, integer)), nil
		case "f":
			if altf != "" {
				return nil, NewError(nil, ctx.NewStringf("# flag not supported for decimal float format, received %v", format))
			}
			var s string
			if prec != "" && !math.IsNaN(self.data) && !math.IsInf(self.data, 0) {
				ndigits, err := strconv.Atoi(prec[1:])
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				// An IEEE-754 double precision floating point number can have
				// at most 1074 fractional digits as a subnormal. Clamp the
				// number of fractional digits to the range [0, 1074].
				precision := min(MAX_PRECISION, max(0, ndigits))
				rounded := roundWithPrecision(self.data, uint(precision))
				s = strconv.FormatFloat(rounded, 'f', precision, 64)
			} else {
				s = self.String()
			}
			if sign == "+" && !math.IsNaN(self.data) && !strings.HasPrefix(s, "-") {
				s = "+" + s
			}
			if wstr != "" {
				width, err := strconv.Atoi(wstr)
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				if len(s) < width {
					if zero == "0" && !math.IsNaN(self.data) && !math.IsInf(self.data, 0) {
						if s[0] == '+' || s[0] == '-' {
							s = string(s[0]) + strings.Repeat("0", width-len(s)) + s[1:]
						} else {
							s = strings.Repeat("0", width-len(s)) + s
						}
					} else {
						s = strings.Repeat(" ", width-len(s)) + s
					}
				}
			}
			return ctx.NewString(s), nil
		default:
			panic("unreachable")
		}
	})
}

func BuiltinNumberFixed(ctx *Context) Value {
	return ctx.NewBuiltin("number::fixed", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		precision, err := ValueAsSafeInteger(arguments[1])
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		if precision < 0 {
			return nil, NewError(nil, ctx.NewStringf("expected non-negative integer, received %v", arguments[1]))
		}

		if math.IsNaN(self.data) || math.IsInf(self.data, 0) {
			return self, nil
		}

		factor := math.Pow(10.0, float64(precision))
		fixed := math.Round(self.data*factor) / float64(factor)
		return ctx.NewNumber(fixed), nil
	})
}

func BuiltinNumberTrunc(ctx *Context) Value {
	return ctx.NewBuiltin("number::trunc", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		return ctx.NewNumber(math.Trunc(self.data)), nil
	})
}

func BuiltinNumberRound(ctx *Context) Value {
	return ctx.NewBuiltin("number::round", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		return ctx.NewNumber(math.Round(self.data)), nil
	})
}

func BuiltinNumberFloor(ctx *Context) Value {
	return ctx.NewBuiltin("number::floor", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		return ctx.NewNumber(math.Floor(self.data)), nil
	})
}

func BuiltinNumberCeil(ctx *Context) Value {
	return ctx.NewBuiltin("number::ceil", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Number)

		return ctx.NewNumber(math.Ceil(self.data)), nil
	})
}

func BuiltinStringInit(ctx *Context) Value {
	return ctx.NewBuiltin("string::init", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.ValueIntoString(nil, arguments[0])
	})
}

func BuiltinStringBytes(ctx *Context) Value {
	return ctx.NewBuiltin("string::bytes", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		vector := ctx.NewEmptyVector()
		bytes := []byte(self.data)
		for i := range bytes {
			err := vector.Push(ctx.NewString(string([]byte{bytes[i]})))
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}
		return vector, nil
	})
}

func BuiltinStringRunes(ctx *Context) Value {
	return ctx.NewBuiltin("string::runes", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		vector := ctx.NewEmptyVector()
		for _, r := range self.data {
			err := vector.Push(ctx.NewString(string(r)))
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}
		return vector, nil
	})
}

func BuiltinStringCount(ctx *Context) Value {
	return ctx.NewBuiltin("string::count", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		return ctx.NewNumber(float64(len(self.data))), nil
	})
}

func BuiltinStringIsEmpty(ctx *Context) Value {
	return ctx.NewBuiltin("string::is_empty", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		return ctx.NewBoolean(len(self.data) == 0), nil
	})
}

func BuiltinStringContains(ctx *Context) Value {
	return ctx.NewBuiltin("string::contains", []Type{TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)

		return ctx.NewBoolean(strings.Contains(self.data, target.data)), nil
	})
}

func BuiltinStringStartsWith(ctx *Context) Value {
	return ctx.NewBuiltin("string::starts_with", []Type{TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)

		return ctx.NewBoolean(strings.HasPrefix(self.data, target.data)), nil
	})
}

func BuiltinStringEndsWith(ctx *Context) Value {
	return ctx.NewBuiltin("string::ends_with", []Type{TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)

		return ctx.NewBoolean(strings.HasSuffix(self.data, target.data)), nil
	})
}

func BuiltinStringTrim(ctx *Context) Value {
	return ctx.NewBuiltin("string::trim", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		return ctx.NewString(strings.TrimSpace(self.data)), nil
	})
}

func BuiltinStringFind(ctx *Context) Value {
	return ctx.NewBuiltin("string::find", []Type{TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)

		found := strings.Index(self.data, target.data)
		if found == -1 {
			return ctx.NewNull(), nil
		}

		return ctx.NewNumber(float64(found)), nil
	})
}

func BuiltinStringRfind(ctx *Context) Value {
	return ctx.NewBuiltin("string::rfind", []Type{TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)

		found := strings.LastIndex(self.data, target.data)
		if found == -1 {
			return ctx.NewNull(), nil
		}

		return ctx.NewNumber(float64(found)), nil
	})
}

func BuiltinStringSlice(ctx *Context) Value {
	return ctx.NewBuiltin("string::slice", []Type{TVal(STRING), TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		bgn := arguments[1].(*Number)
		bgnIndex, err := ValueAsIndex(bgn)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("attempted string::slice with invalid begin index %v (%s)", bgn, err.Error()))
		}
		if bgnIndex > len(self.data) {
			return nil, NewError(nil, ctx.NewStringf("attempted string::slice with invalid begin index %v (string has a count of %v)", bgn, len(self.data)))
		}

		end := arguments[2].(*Number)
		endIndex, err := ValueAsIndex(end)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("attempted string::slice with invalid end index %v (%s)", end, err.Error()))
		}
		if endIndex > len(self.data) {
			return nil, NewError(nil, ctx.NewStringf("attempted string::slice with invalid end index %v (string has a count of %v)", end, len(self.data)))
		}

		if endIndex < bgnIndex {
			return nil, NewError(nil, ctx.NewString("attempted string::slice with invalid indices (slice end is less than slice begin)"))
		}

		return ctx.NewString(self.data[bgnIndex:endIndex]), nil
	})
}

func BuiltinStringSplit(ctx *Context) Value {
	return ctx.NewBuiltin("string::split", []Type{TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)

		vector := ctx.NewEmptyVector()
		if len(target.data) == 0 {
			for _, r := range self.data {
				err := vector.Push(ctx.NewString(string(r)))
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return vector, nil
		}

		split := strings.Split(self.data, target.data)
		for i := range split {
			err := vector.Push(ctx.NewString(split[i]))
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}
		return vector, nil
	})
}

func BuiltinStringJoin(ctx *Context) Value {
	return ctx.NewBuiltin("string::join", []Type{TVal(STRING), TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		vector := arguments[1].(*Vector)

		count := 0
		for index, value := range vector.elements() {
			string, ok := value.(*String)
			if !ok {
				return nil, NewError(
					nil,
					ctx.NewStringf("expected string value for vector element at index %v, received %s", index, value.Typename()),
				)
			}
			if index != 0 {
				count += len(self.data)
			}
			count += len(string.data)
			if count > MAX_INDEX_INTEGER {
				return nil, NewError(nil, ctx.NewStringf("result string exceeds maximum count of %v", MAX_INDEX_INTEGER))
			}
		}

		var sb strings.Builder
		sb.Grow(count)
		for index, value := range vector.elements() {
			if index != 0 {
				sb.WriteString(self.data)
			}
			sb.WriteString(value.(*String).data)
		}

		return ctx.NewString(sb.String()), nil
	})
}

func BuiltinStringCut(ctx *Context) Value {
	return ctx.NewBuiltin("string::cut", []Type{TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)

		found := strings.Index(self.data, target.data)
		if found == -1 {
			return ctx.NewNull(), nil
		}

		prefix := ctx.NewString(self.data[0:found])
		suffix := ctx.NewString(self.data[found+len(target.data):])
		result, err := ctx.NewMap([]MapPair{
			{ctx.NewString("prefix"), prefix},
			{ctx.NewString("suffix"), suffix},
		})
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinStringRepeat(ctx *Context) Value {
	return ctx.NewBuiltin("string::repeat", []Type{TVal(STRING), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		count, err := ValueAsSafeInteger(arguments[1])
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		if count < 0 {
			return nil, NewError(nil, ctx.NewStringf("expected non-negative integer, received %v", arguments[1]))
		}
		if count != 0 && int64(len(self.data)) > MAX_INDEX_INTEGER/count {
			return nil, NewError(nil, ctx.NewStringf("result string exceeds maximum count of %v", MAX_INDEX_INTEGER))
		}

		return ctx.NewString(strings.Repeat(self.data, int(count))), nil
	})
}

func BuiltinStringReplace(ctx *Context) Value {
	return ctx.NewBuiltin("string::replace", []Type{TVal(STRING), TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)
		target := arguments[1].(*String)
		replacement := arguments[2].(*String)

		replaced := strings.ReplaceAll(self.data, target.data, replacement.data)
		if len(replaced) > MAX_INDEX_INTEGER {
			return nil, NewError(nil, ctx.NewStringf("result string exceeds maximum count of %v", MAX_INDEX_INTEGER))
		}

		return ctx.NewString(replaced), nil
	})
}

func BuiltinStringToTitle(ctx *Context) Value {
	return ctx.NewBuiltin("string::to_title", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		c := cases.Title(language.Und)
		return ctx.NewString(c.String(self.data)), nil
	})
}

func BuiltinStringToUpper(ctx *Context) Value {
	return ctx.NewBuiltin("string::to_upper", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		return ctx.NewString(strings.ToUpper(self.data)), nil
	})
}

func BuiltinStringToLower(ctx *Context) Value {
	return ctx.NewBuiltin("string::to_lower", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*String)

		return ctx.NewString(strings.ToLower(self.data)), nil
	})
}

func BuiltinRegexpInit(ctx *Context) Value {
	return ctx.NewBuiltin("regexp::init", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		text := arguments[0].(*String)

		value, err := ctx.NewRegexp(text.data)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}

		return value, nil
	})
}

// Returns a vector containing the subgroups of the first occurrence of the
// regular expression within the provided string. This function does *not*
// update the environment regular expression match state (e.g. $0, $1, etc. is
// not changed). Returns null if no match was found.
func BuiltinRegexpMatch(ctx *Context) Value {
	return ctx.NewBuiltin("regexp::match", []Type{TVal(REGEXP), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Regexp)
		text := arguments[1].(*String)

		match := self.data.FindStringSubmatchIndex(text.data)
		if match == nil {
			return ctx.NewNull(), nil
		}

		groups := []Value{} // groups[0] is the whole match
		for bgn := 0; bgn < len(match); bgn += 2 {
			end := bgn + 2
			groupBgnEnd := match[bgn:end]
			if groupBgnEnd[0] == -1 {
				groups = append(groups, ctx.NewNull())
				continue
			}
			groups = append(groups, ctx.NewString(text.data[groupBgnEnd[0]:groupBgnEnd[1]]))
		}

		result, err := ctx.NewVector(groups)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

// Returns a vector of vectors containing each non-overlapping occurrence of
// the regular expression within the provided string. This function does *not*
// update the environment regular expression match state (e.g. $0, $1, etc. is
// not changed).
func BuiltinRegexpMatchAll(ctx *Context) Value {
	return ctx.NewBuiltin("regexp::match_all", []Type{TVal(REGEXP), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Regexp)
		text := arguments[1].(*String)

		matches := self.data.FindAllStringSubmatchIndex(text.data, -1)

		occurrences := []Value{}
		for _, match := range matches {
			groups := []Value{} // groups[0] is the whole match
			for bgn := 0; bgn < len(match); bgn += 2 {
				end := bgn + 2
				groupBgnEnd := match[bgn:end]
				if groupBgnEnd[0] == -1 {
					groups = append(groups, ctx.NewNull())
					continue
				}
				groups = append(groups, ctx.NewString(text.data[groupBgnEnd[0]:groupBgnEnd[1]]))
			}

			vector, err := ctx.NewVector(groups)
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			occurrences = append(occurrences, vector)
		}

		result, err := ctx.NewVector(occurrences)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinRegexpSplit(ctx *Context) Value {
	return ctx.NewBuiltin("regexp::split", []Type{TVal(REGEXP), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Regexp)
		text := arguments[1].(*String)

		result := ctx.NewEmptyVector()
		for _, s := range self.data.Split(text.data, -1) {
			err := result.Push(ctx.NewString(s))
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}

		return result, nil
	})
}

func BuiltinRegexpReplace(ctx *Context) Value {
	return ctx.NewBuiltin("regexp::replace", []Type{TVal(REGEXP), TVal(STRING), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Regexp)
		text := arguments[1].(*String)
		replacement := arguments[2].(*String)

		replaced := self.data.ReplaceAllLiteralString(text.data, replacement.data)
		if len(replaced) > MAX_INDEX_INTEGER {
			return nil, NewError(nil, ctx.NewStringf("result string exceeds maximum count of %v", MAX_INDEX_INTEGER))
		}

		return ctx.NewString(replaced), nil
	})
}

func BuiltinVectorInit(ctx *Context) Value {
	return ctx.NewBuiltin("vector::init", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0]

		if metaFunction, ok := MetaFunction(ctx, value, ctx.constStringNext); ok {
			if !callableSelfIsPassedByReference(metaFunction) {
				return nil, NewError(nil, ctx.NewString("iterator next must receive self by reference (declared with function.&(self))"))
			}
			reference := ctx.newReference(value)
			defer unmarkReferenced(value)
			result := ctx.NewEmptyVector()
			for {
				iterated, err := call(ctx, nil, metaFunction, []Value{reference})
				if err != nil {
					if error, ok := err.(Error); ok {
						if _, ok := error.Value.(*Null); ok {
							break // end-of-iteration
						}
					}
					return nil, err
				}
				err = result.Push(iterated.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueNumber, ok := value.(*Number); ok {
			integer, err := ValueAsSafeInteger(valueNumber)
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			if integer < 0 {
				return nil, NewError(nil, ctx.NewStringf("expected non-negative integer, received %v", valueNumber))
			}
			if integer > MAX_INDEX_INTEGER {
				return nil, NewError(nil, ctx.NewStringf("result vector exceeds maximum count of %v", MAX_INDEX_INTEGER))
			}

			elements := make([]Value, integer)
			for i := range elements {
				elements[i] = ctx.NewNull()
			}
			return ctx.NewVector(elements)
		}

		if valueVector, ok := value.(*Vector); ok {
			result := ctx.NewEmptyVector()
			for _, element := range valueVector.elements() {
				err := result.Push(element.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueMap, ok := value.(*Map); ok {
			result := ctx.NewEmptyVector()
			for _, pair := range valueMap.Pairs() {
				pair, err := ctx.NewMap([]MapPair{
					{ctx.constStringKey.Copy(), pair.Key.Copy()},
					{ctx.constStringValue.Copy(), pair.Value.Copy()},
				})
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				err = result.Push(pair)
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueSet, ok := value.(*Set); ok {
			result := ctx.NewEmptyVector()
			for _, element := range valueSet.Elements() {
				err := result.Push(element.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		return nil, NewError(nil, ctx.NewStringf("cannot convert value %v to vector", value))
	})
}

func BuiltinVectorCount(ctx *Context) Value {
	return ctx.NewBuiltin("vector::count", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		return ctx.NewNumber(float64(self.Count())), nil
	})
}

func BuiltinVectorIsEmpty(ctx *Context) Value {
	return ctx.NewBuiltin("vector::is_empty", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		return ctx.NewBoolean(self.Count() == 0), nil
	})
}

func BuiltinVectorContains(ctx *Context) Value {
	return ctx.NewBuiltin("vector::contains", []Type{TVal(VECTOR), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)
		target := arguments[1]

		for _, element := range self.elements() {
			if element.Equal(target) {
				return ctx.NewBoolean(true), nil
			}
		}

		return ctx.NewBoolean(false), nil
	})
}

func BuiltinVectorInsert(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("vector::insert", []Type{TRef(TVal(VECTOR)), TVal(NUMBER), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Vector)

		index, err := ValueAsIndex(arguments[1])
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::insert with invalid index %v (%s)", arguments[1], err.Error()))
		}

		if index > delf.Count() {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::insert with invalid index %v (vector has a count of %v)", index, delf.Count()))
		}

		err = delf.Insert(index, arguments[2].Copy())
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid vector::insert operation (%s)", err.Error()))
		}

		return ctx.NewNull(), nil
	})
}

func BuiltinVectorRemove(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("vector::remove", []Type{TRef(TVal(VECTOR)), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Vector)

		index, err := ValueAsIndex(arguments[1])
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::remove with invalid index %v (%s)", arguments[1], err.Error()))
		}

		if index >= delf.Count() {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::remove with invalid index %v (vector has a count of %v)", index, delf.Count()))
		}

		value, err := delf.Remove(index)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid vector::remove operation (%s)", err.Error()))
		}

		return value, nil
	})
}

func BuiltinVectorPush(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("vector::push", []Type{TRef(TVal(VECTOR)), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Vector)

		err := delf.Push(arguments[1].Copy())
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid vector::push operation (%s)", err.Error()))
		}

		return ctx.NewNull(), nil
	})
}

func BuiltinVectorPop(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("vector::pop", []Type{TRef(TVal(VECTOR))}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Vector)

		if delf.Count() == 0 {
			return nil, NewError(nil, ctx.NewString("attempted vector::pop on an empty vector"))
		}

		value, err := delf.Pop()
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid vector::pop operation (%s)", err.Error()))
		}

		return value, nil
	})
}

func BuiltinVectorAny(ctx *Context) Value {
	return ctx.NewBuiltin("vector::any", []Type{TVal(VECTOR), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		for _, element := range self.elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if resultBoolean.data {
				return ctx.NewBoolean(true), nil
			}
		}

		return ctx.NewBoolean(false), nil
	})
}

func BuiltinVectorAll(ctx *Context) Value {
	return ctx.NewBuiltin("vector::all", []Type{TVal(VECTOR), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		for _, element := range self.elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if !resultBoolean.data {
				return ctx.NewBoolean(false), nil
			}
		}

		return ctx.NewBoolean(true), nil
	})
}

func BuiltinVectorMap(ctx *Context) Value {
	return ctx.NewBuiltin("vector::map", []Type{TVal(VECTOR), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		mapped := []Value{}
		for _, element := range self.elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			mapped = append(mapped, result.Copy())
		}

		result, err := ctx.NewVector(mapped)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinVectorFilter(ctx *Context) Value {
	return ctx.NewBuiltin("vector::filter", []Type{TVal(VECTOR), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		filtered := []Value{}
		for _, element := range self.elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if resultBoolean.data {
				filtered = append(filtered, element.Copy())
			}
		}

		result, err := ctx.NewVector(filtered)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinVectorReduce(ctx *Context) Value {
	return ctx.NewBuiltin("vector::reduce", []Type{TVal(VECTOR), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		if self.Count() == 0 {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::reduce on an empty vector"))
		}

		if self.Count() == 1 {
			return self.Get(0).Copy(), nil
		}

		accumulator := self.Get(0).Copy()
		for _, element := range self.elements()[1:] {
			result, err := call(ctx, nil, arguments[1], []Value{accumulator.Copy(), element.Copy()})
			if err != nil {
				return nil, err
			}
			accumulator = moveOrCopy(result)
		}

		return moveOrCopy(accumulator), nil
	})
}

func BuiltinVectorFold(ctx *Context) Value {
	return ctx.NewBuiltin("vector::fold", []Type{TVal(VECTOR), TVal(ANY), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)
		accumulator := arguments[1].Copy()

		for _, element := range self.elements() {
			result, err := call(ctx, nil, arguments[2], []Value{accumulator.Copy(), element.Copy()})
			if err != nil {
				return nil, err
			}
			accumulator = moveOrCopy(result)
		}

		return moveOrCopy(accumulator), nil
	})
}

func BuiltinVectorFind(ctx *Context) Value {
	return ctx.NewBuiltin("vector::find", []Type{TVal(VECTOR), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)
		target := arguments[1]

		elements := self.elements()
		for index := range elements {
			if elements[index].Equal(target) {
				return ctx.NewNumber(float64(index)), nil
			}
		}

		return ctx.NewNull(), nil
	})
}

func BuiltinVectorRfind(ctx *Context) Value {
	return ctx.NewBuiltin("vector::rfind", []Type{TVal(VECTOR), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)
		target := arguments[1]

		elements := self.elements()
		for i := range elements {
			index := len(elements) - i - 1
			if elements[index].Equal(target) {
				return ctx.NewNumber(float64(index)), nil
			}
		}

		return ctx.NewNull(), nil
	})
}

func BuiltinVectorSlice(ctx *Context) Value {
	return ctx.NewBuiltin("vector::slice", []Type{TVal(VECTOR), TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		bgn := arguments[1].(*Number)
		bgnIndex, err := ValueAsIndex(bgn)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::slice with invalid begin index %v (%s)", bgn, err.Error()))
		}
		if bgnIndex > self.Count() {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::slice with invalid begin index %v (vector has a count of %v)", bgn, self.Count()))
		}

		end := arguments[2].(*Number)
		endIndex, err := ValueAsIndex(end)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::slice with invalid end index %v (%s)", end, err.Error()))
		}
		if endIndex > self.Count() {
			return nil, NewError(nil, ctx.NewStringf("attempted vector::slice with invalid end index %v (vector has a count of %v)", end, self.Count()))
		}

		if endIndex < bgnIndex {
			return nil, NewError(nil, ctx.NewString("attempted vector::slice with invalid indices (slice end is less than slice begin)"))
		}

		result := ctx.NewEmptyVector()
		for i := bgnIndex; i < endIndex; i += 1 {
			err := result.Push(self.Get(i).Copy())
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}

		return result, nil
	})
}

func BuiltinVectorRepeat(ctx *Context) Value {
	return ctx.NewBuiltin("vector::repeat", []Type{TVal(VECTOR), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		count, err := ValueAsSafeInteger(arguments[1])
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		if count < 0 {
			return nil, NewError(nil, ctx.NewStringf("expected non-negative integer, received %v", arguments[1]))
		}
		if count != 0 && int64(self.Count()) > MAX_INDEX_INTEGER/count {
			return nil, NewError(nil, ctx.NewStringf("result vector exceeds maximum count of %v", MAX_INDEX_INTEGER))
		}

		source := self.elements()
		elements := make([]Value, int64(len(source))*count)
		for i := range elements {
			elements[i] = source[i%len(source)].Copy()
		}

		return ctx.NewVector(elements)
	})
}

func BuiltinVectorReversed(ctx *Context) Value {
	return ctx.NewBuiltin("vector::reversed", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Vector)

		elements := []Value{}
		for _, element := range self.elements() {
			elements = append(elements, element.Copy())
		}
		slices.Reverse(elements)

		result, err := ctx.NewVector(elements)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinVectorSorted(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("vector::sorted", `
let sort = function(x) {
	if x.count() <= 1 {
		return x;
	}
	let mid = (x.count() / 2).trunc();
	let lo = sort(x.slice(0, mid));
	let hi = sort(x.slice(mid, x.count()));
	let lo_index = 0;
	let hi_index = 0;
	let result = [];
	for _ in x.count() {
		if lo_index == lo.count() {
			result.push(hi[hi_index]);
			hi_index = hi_index + 1;
			continue;
		}
		if hi_index == hi.count() {
			result.push(lo[lo_index]);
			lo_index = lo_index + 1;
			continue;
		}
		let lo_value = lo[lo_index];
		let hi_value = hi[hi_index];
		if lo_value < hi_value {
			result.push(lo_value);
			lo_index = lo_index + 1;
			continue;
		}
		if lo_value > hi_value {
			result.push(hi[hi_index]);
			hi_index = hi_index + 1;
			continue;
		}
		# When equal, take from the lower vector by convention.
		result.push(lo_value);
		lo_index = lo_index + 1;
	}
	return result;
};
return function(self) {
	if not ty::is_vector(self) {
		error $"expected vector value for argument 1, received {typename(self)}";
	}

	# NaN values which are unable to be ordered by the comparison operators.
	# Canonically place NaN values at the end of the sorted vector.
	let nans = [];
	let vals = self.filter(function(x) {
		if x == NaN {
			nans.push(x);
			return false;
		}
		return true;
	});

	try { return sort(vals) + nans; } catch err { error err; }
};
`)

	return ctx.NewBuiltin("vector::sorted", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinVectorSortedBy(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("vector::sorted_by", `
let sort = function(x, compare) {
	if x.count() <= 1 {
		return x;
	}
	let mid = (x.count() / 2).trunc();
	let lo = sort(x.slice(0, mid), compare);
	let hi = sort(x.slice(mid, x.count()), compare);
	let lo_index = 0;
	let hi_index = 0;
	let result = [];
	for _ in x.count() {
		if lo_index == lo.count() {
			result.push(hi[hi_index]);
			hi_index = hi_index + 1;
			continue;
		}
		if hi_index == hi.count() {
			result.push(lo[lo_index]);
			lo_index = lo_index + 1;
			continue;
		}
		let lo_value = lo[lo_index];
		let hi_value = hi[hi_index];
		let cmp = compare(lo_value, hi_value);
		if cmp < 0 {
			result.push(lo_value);
			lo_index = lo_index + 1;
			continue;
		}
		if cmp > 0 {
			result.push(hi_value);
			hi_index = hi_index + 1;
			continue;
		}
		if cmp != 0 {
			# Catch-all comparator result error assuming NaN was returned.
			# NaN < 0 is false
			# NaN > 0 is false
			# NaN != 0 is true
			error $"comparison function {compare} returned {repr(cmp)}";
		}
		# When equal, take from the lower vector by convention.
		result.push(lo_value);
		lo_index = lo_index + 1;
	}
	return result;
};
return function(self, compare) {
	if not ty::is_vector(self) {
		error $"expected vector value for argument 1, received {typename(self)}";
	}

	try { return sort(self, compare); } catch err { error err; }
};
`)

	return ctx.NewBuiltin("vector::sorted_by", []Type{TVal(VECTOR), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinVectorIntoIterator(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("vector::into_iterator", `
return function(self) {
	let vector_iterator = type extends iterator {
		.next = function.&(self) {
			if self.index >= self.vector.count() {
				return iterator::eoi();
			}
			let current = self.vector[self.index];
			self.index = self.index + 1;
			return current;
		},
	};
	return new vector_iterator {
		.vector = self,
		.index = 0,
	};
};
	`)

	return ctx.NewBuiltin("vector::into_iterator", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinVectorIntoVector(ctx *Context) Value {
	return ctx.NewBuiltin("vector::into_vector", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		return arguments[0].Copy(), nil
	})
}

func BuiltinVectorIntoMap(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("vector::into_map", `
return function(self) {
	return self.into_iterator().into_map();
};
	`)

	return ctx.NewBuiltin("vector::into_map", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinVectorIntoSet(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("vector::into_set", `
return function(self) {
	return self.into_iterator().into_set();
};
	`)

	return ctx.NewBuiltin("vector::into_set", []Type{TVal(VECTOR)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMapInit(ctx *Context) Value {
	return ctx.NewBuiltin("map::init", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0]

		if metaFunction, ok := MetaFunction(ctx, value, ctx.constStringNext); ok {
			if !callableSelfIsPassedByReference(metaFunction) {
				return nil, NewError(nil, ctx.NewString("iterator next must receive self by reference (declared with function.&(self))"))
			}
			reference := ctx.newReference(value)
			defer unmarkReferenced(value)
			result := ctx.NewEmptyMap()
			for {
				iterated, err := call(ctx, nil, metaFunction, []Value{reference})
				if err != nil {
					if error, ok := err.(Error); ok {
						if _, ok := error.Value.(*Null); ok {
							break // end-of-iteration
						}
					}
					return nil, err
				}
				iteratedMap, ok := iterated.(*Map)
				if !ok || iteratedMap.Count() != 2 {
					return nil, NewError(nil, ctx.NewStringf("iterator next must return a two element map, received %v", iterated))
				}
				iteratedKey, iteratedHasKey := iteratedMap.Lookup(ctx.constStringKey)
				iteratedValue, iteratedHasValue := iteratedMap.Lookup(ctx.constStringValue)
				if !iteratedHasKey || !iteratedHasValue {
					return nil, NewError(nil, ctx.NewStringf("expected iterator value to be a two element map with keys %v and %v, received %v", ctx.constStringKey, ctx.constStringValue, iterated))
				}
				err = result.Insert(iteratedKey.Copy(), iteratedValue.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueVector, ok := value.(*Vector); ok {
			result := ctx.NewEmptyMap()
			for _, element := range valueVector.elements() {
				elementMap, ok := element.(*Map)
				if !ok || elementMap.Count() != 2 {
					return nil, NewError(nil, ctx.NewStringf("expected vector element to be a two element map, received %v", element))
				}
				elementKey, elementHasKey := elementMap.Lookup(ctx.constStringKey)
				elementValue, elementHasValue := elementMap.Lookup(ctx.constStringValue)
				if !elementHasKey || !elementHasValue {
					return nil, NewError(nil, ctx.NewStringf("expected vector element to be a two element map with keys %v and %v, received %v", ctx.constStringKey, ctx.constStringValue, element))
				}
				err := result.Insert(elementKey.Copy(), elementValue.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueMap, ok := value.(*Map); ok {
			result := ctx.NewEmptyMap()
			for _, pair := range valueMap.Pairs() {
				err := result.Insert(pair.Key.Copy(), pair.Value.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueSet, ok := value.(*Set); ok {
			result := ctx.NewEmptyMap()
			for _, element := range valueSet.Elements() {
				elementMap, ok := element.(*Map)
				if !ok || elementMap.Count() != 2 {
					return nil, NewError(nil, ctx.NewStringf("expected set element to be a two element map, received %v", element))
				}
				elementKey, elementHasKey := elementMap.Lookup(ctx.constStringKey)
				elementValue, elementHasValue := elementMap.Lookup(ctx.constStringValue)
				if !elementHasKey || !elementHasValue {
					return nil, NewError(nil, ctx.NewStringf("expected set element to be a two element map with keys %v and %v, received %v", ctx.constStringKey, ctx.constStringValue, element))
				}
				err := result.Insert(elementKey.Copy(), elementValue.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		return nil, NewError(nil, ctx.NewStringf("cannot convert value %v to map", value))
	})
}

func BuiltinMapCount(ctx *Context) Value {
	return ctx.NewBuiltin("map::count", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		return ctx.NewNumber(float64(self.Count())), nil
	})
}

func BuiltinMapIsEmpty(ctx *Context) Value {
	return ctx.NewBuiltin("map::is_empty", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		return ctx.NewBoolean(self.Count() == 0), nil
	})
}

func BuiltinMapContains(ctx *Context) Value {
	return ctx.NewBuiltin("map::contains", []Type{TVal(MAP), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)
		target := arguments[1]

		_, ok := self.Lookup(target)

		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinMapInsert(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("map::insert", []Type{TRef(TVal(MAP)), TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Map)

		k := arguments[1]
		v := arguments[2]

		err := delf.Insert(k.Copy(), v.Copy())
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid map::insert operation (%s)", err.Error()))
		}

		return ctx.NewNull(), nil
	})
}

func BuiltinMapRemove(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("map::remove", []Type{TRef(TVal(MAP)), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Map)

		k := arguments[1]

		lookup, ok := delf.Lookup(k)
		if !ok {
			return nil, NewError(nil, ctx.NewStringf("attempted map::remove on a map without key %v", k))
		}

		err := delf.Remove(k)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid map::remove operation (%s)", err.Error()))
		}

		return lookup.Copy(), nil
	})
}

func BuiltinMapAny(ctx *Context) Value {
	return ctx.NewBuiltin("map::any", []Type{TVal(MAP), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		for _, element := range self.Pairs() {
			pair, err := ctx.NewMap([]MapPair{
				{ctx.constStringKey.Copy(), element.Key.Copy()},
				{ctx.constStringValue.Copy(), element.Value.Copy()},
			})
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			result, err := call(ctx, nil, arguments[1], []Value{pair})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if resultBoolean.data {
				return ctx.NewBoolean(true), nil
			}
		}

		return ctx.NewBoolean(false), nil
	})
}

func BuiltinMapAll(ctx *Context) Value {
	return ctx.NewBuiltin("map::all", []Type{TVal(MAP), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		for _, element := range self.Pairs() {
			pair, err := ctx.NewMap([]MapPair{
				{ctx.constStringKey.Copy(), element.Key.Copy()},
				{ctx.constStringValue.Copy(), element.Value.Copy()},
			})
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			result, err := call(ctx, nil, arguments[1], []Value{pair})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if !resultBoolean.data {
				return ctx.NewBoolean(false), nil
			}
		}

		return ctx.NewBoolean(true), nil
	})
}

func BuiltinMapMap(ctx *Context) Value {
	return ctx.NewBuiltin("map::map", []Type{TVal(MAP), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		mapped := []MapPair{}
		for _, element := range self.Pairs() {
			pair, err := ctx.NewMap([]MapPair{
				{ctx.constStringKey.Copy(), element.Key.Copy()},
				{ctx.constStringValue.Copy(), element.Value.Copy()},
			})
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			result, err := call(ctx, nil, arguments[1], []Value{pair})
			if err != nil {
				return nil, err
			}

			resultMap, ok := result.(*Map)
			if !ok || resultMap.Count() != 2 {
				return nil, NewError(nil, ctx.NewStringf("%v must return a two element map, received %v", arguments[1], result))
			}
			resultKey, resultHasKey := resultMap.Lookup(ctx.constStringKey)
			resultValue, resultHasValue := resultMap.Lookup(ctx.constStringValue)
			if !resultHasKey || !resultHasValue {
				return nil, NewError(nil, ctx.NewStringf("expected %v return value to be a two element map with keys %v and %v, received %v", arguments[1], ctx.constStringKey, ctx.constStringValue, result))
			}

			mapped = append(mapped, MapPair{resultKey.Copy(), resultValue.Copy()})
		}

		result, err := ctx.NewMap(mapped)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinMapFilter(ctx *Context) Value {
	return ctx.NewBuiltin("map::filter", []Type{TVal(MAP), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		filtered := []MapPair{}
		for _, element := range self.Pairs() {
			pair, err := ctx.NewMap([]MapPair{
				{ctx.constStringKey.Copy(), element.Key.Copy()},
				{ctx.constStringValue.Copy(), element.Value.Copy()},
			})
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			result, err := call(ctx, nil, arguments[1], []Value{pair})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if resultBoolean.data {
				filtered = append(filtered, MapPair{element.Key.Copy(), element.Value.Copy()})
			}
		}

		result, err := ctx.NewMap(filtered)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinMapGet(ctx *Context) Value {
	return ctx.NewBuiltin("map::get", []Type{TVal(MAP), TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)
		k := arguments[1]
		d := arguments[2]

		lookup, ok := self.Lookup(k)
		if ok {
			return lookup.Copy(), nil
		}

		return d.Copy(), nil
	})
}

func BuiltinMapKeys(ctx *Context) Value {
	return ctx.NewBuiltin("map::keys", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		pairs := self.Pairs()
		result := ctx.NewEmptyVector()
		for _, pair := range pairs {
			err := result.Push(pair.Key.Copy())
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}

		return result, nil
	})
}

func BuiltinMapValues(ctx *Context) Value {
	return ctx.NewBuiltin("map::values", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		pairs := self.Pairs()
		result := ctx.NewEmptyVector()
		for _, pair := range pairs {
			err := result.Push(pair.Value.Copy())
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}

		return result, nil
	})
}

func BuiltinMapPairs(ctx *Context) Value {
	return ctx.NewBuiltin("map::pairs", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Map)

		pairs := self.Pairs()
		result := ctx.NewEmptyVector()
		for _, pair := range pairs {
			pair, err := ctx.NewMap([]MapPair{
				{ctx.NewString("key"), pair.Key.Copy()},
				{ctx.NewString("value"), pair.Value.Copy()},
			})
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			err = result.Push(pair)
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
		}

		return result, nil
	})
}

func BuiltinMapUnion(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("map::union", `
return function(a, b) {
	if not ty::is_map(a) or not ty::is_map(b) {
		error $"attempted map::union of values {repr(a)} and {repr(b)}";
	}

	let result = Map{};
	for k, v in a {
		map::insert(result.&, k, v);
	}
	for k, v in b {
		map::insert(result.&, k, v);
	}
	return result;
};
	`)

	return ctx.NewBuiltin("map::union", []Type{TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMapIntoIterator(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("map::into_iterator", `
return function(self) {
	let map_iterator = type extends iterator {
		.next = function.&(self) {
			if self.index >= self.pairs.count() {
				return iterator::eoi();
			}
			let current = self.pairs[self.index];
			self.index = self.index + 1;
			return current;
		},
	};
	return new map_iterator {
		.pairs = vector::init(self),
		.index = 0,
	};
};
	`)

	return ctx.NewBuiltin("map::into_iterator", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMapIntoVector(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("map::into_vector", `
return function(self) {
	return self.into_iterator().into_vector();
};
	`)

	return ctx.NewBuiltin("map::into_vector", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMapIntoMap(ctx *Context) Value {
	return ctx.NewBuiltin("map::into_map", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		return arguments[0].Copy(), nil
	})
}

func BuiltinMapIntoSet(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("map::into_set", `
return function(self) {
	return self.into_iterator().into_set();
};
	`)

	return ctx.NewBuiltin("map::into_set", []Type{TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinSetInit(ctx *Context) Value {
	return ctx.NewBuiltin("set::init", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0]

		if metaFunction, ok := MetaFunction(ctx, value, ctx.constStringNext); ok {
			if !callableSelfIsPassedByReference(metaFunction) {
				return nil, NewError(nil, ctx.NewString("iterator next must receive self by reference (declared with function.&(self))"))
			}
			reference := ctx.newReference(value)
			defer unmarkReferenced(value)
			result := ctx.NewEmptySet()
			for {
				iterated, err := call(ctx, nil, metaFunction, []Value{reference})
				if err != nil {
					if error, ok := err.(Error); ok {
						if _, ok := error.Value.(*Null); ok {
							break // end-of-iteration
						}
					}
					return nil, err
				}
				err = result.Insert(iterated.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueVector, ok := value.(*Vector); ok {
			result := ctx.NewEmptySet()
			for _, element := range valueVector.elements() {
				err := result.Insert(element.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueMap, ok := value.(*Map); ok {
			result := ctx.NewEmptySet()
			for _, pair := range valueMap.Pairs() {
				element, err := ctx.NewMap([]MapPair{
					{ctx.constStringKey.Copy(), pair.Key.Copy()},
					{ctx.constStringValue.Copy(), pair.Value.Copy()},
				})
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				err = result.Insert(element)
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		if valueSet, ok := value.(*Set); ok {
			result := ctx.NewEmptySet()
			for _, element := range valueSet.Elements() {
				err := result.Insert(element.Copy())
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
			}
			return result, nil
		}

		return nil, NewError(nil, ctx.NewStringf("cannot convert value %v to set", value))
	})
}

func BuiltinSetCount(ctx *Context) Value {
	return ctx.NewBuiltin("set::count", []Type{TVal(SET)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)

		return ctx.NewNumber(float64(self.Count())), nil
	})
}

func BuiltinSetIsEmpty(ctx *Context) Value {
	return ctx.NewBuiltin("set::is_empty", []Type{TVal(SET)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)

		return ctx.NewBoolean(self.Count() == 0), nil
	})
}

func BuiltinSetContains(ctx *Context) Value {
	return ctx.NewBuiltin("set::contains", []Type{TVal(SET), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)
		target := arguments[1]

		_, ok := self.Lookup(target)

		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinSetInsert(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("set::insert", []Type{TRef(TVal(SET)), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Set)
		element := arguments[1]

		err := delf.Insert(element.Copy())
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid set::insert operation (%s)", err.Error()))
		}

		return ctx.NewNull(), nil
	})
}

func BuiltinSetRemove(ctx *Context) Value {
	return ctx.NewBuiltinWithSelfByReference("set::remove", []Type{TRef(TVal(SET)), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Reference)
		delf := self.data.(*Set)
		element := arguments[1]

		lookup, ok := delf.Lookup(element)
		if !ok {
			return nil, NewError(nil, ctx.NewStringf("attempted set::remove on a set without element %v", element))
		}

		err := delf.Remove(element)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("invalid set::remove operation (%s)", err.Error()))
		}

		return lookup.Copy(), nil
	})
}

func BuiltinSetAny(ctx *Context) Value {
	return ctx.NewBuiltin("set::any", []Type{TVal(SET), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)

		for _, element := range self.Elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if resultBoolean.data {
				return ctx.NewBoolean(true), nil
			}
		}

		return ctx.NewBoolean(false), nil
	})
}

func BuiltinSetAll(ctx *Context) Value {
	return ctx.NewBuiltin("set::all", []Type{TVal(SET), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)

		for _, element := range self.Elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if !resultBoolean.data {
				return ctx.NewBoolean(false), nil
			}
		}

		return ctx.NewBoolean(true), nil
	})
}

func BuiltinSetMap(ctx *Context) Value {
	return ctx.NewBuiltin("set::map", []Type{TVal(SET), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)

		mapped := []Value{}
		for _, element := range self.Elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			mapped = append(mapped, result.Copy())
		}

		result, err := ctx.NewSet(mapped)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinSetFilter(ctx *Context) Value {
	return ctx.NewBuiltin("set::filter", []Type{TVal(SET), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)

		filtered := []Value{}
		for _, element := range self.Elements() {
			result, err := call(ctx, nil, arguments[1], []Value{element.Copy()})
			if err != nil {
				return nil, err
			}

			resultBoolean, ok := result.(*Boolean)
			if !ok {
				return nil, NewError(nil, ctx.NewStringf("expected function %v to return a boolean (received %s %v)", arguments[1], result.Typename(), result))
			}

			if resultBoolean.data {
				filtered = append(filtered, element.Copy())
			}
		}

		result, err := ctx.NewSet(filtered)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinSetReduce(ctx *Context) Value {
	return ctx.NewBuiltin("set::reduce", []Type{TVal(SET), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)

		if self.Count() == 0 {
			return nil, NewError(nil, ctx.NewStringf("attempted set::reduce on an empty set"))
		}

		elements := self.Elements()
		accumulator := elements[0].Copy()
		for _, element := range elements[1:] {
			result, err := call(ctx, nil, arguments[1], []Value{accumulator.Copy(), element.Copy()})
			if err != nil {
				return nil, err
			}
			accumulator = moveOrCopy(result)
		}

		return moveOrCopy(accumulator), nil
	})
}

func BuiltinSetFold(ctx *Context) Value {
	return ctx.NewBuiltin("set::fold", []Type{TVal(SET), TVal(ANY), TVal(CALLABLE)}, func(ctx *Context, arguments []Value) (Value, error) {
		self := arguments[0].(*Set)
		accumulator := arguments[1].Copy()

		for _, element := range self.Elements() {
			result, err := call(ctx, nil, arguments[2], []Value{accumulator.Copy(), element.Copy()})
			if err != nil {
				return nil, err
			}
			accumulator = moveOrCopy(result)
		}

		return moveOrCopy(accumulator), nil
	})
}

func BuiltinSetUnion(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("set::union", `
return function(a, b) {
	if not ty::is_set(a) or not ty::is_set(b) {
		error $"attempted set::union of values {repr(a)} and {repr(b)}";
	}

	let result = Set{};
	for x in a {
		set::insert(result.&, x);
	}
	for x in b {
		set::insert(result.&, x);
	}
	return result;
};
	`)

	return ctx.NewBuiltin("set::union", []Type{TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinSetIntersection(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("set::intersection", `
return function(a, b) {
	if not ty::is_set(a) or not ty::is_set(b) {
		error $"attempted set::intersection of values {repr(a)} and {repr(b)}";
	}

	let result = Set{};
	for x in a {
		if b.contains(x) {
			set::insert(result.&, x);
		}
	}
	return result;
};
	`)

	return ctx.NewBuiltin("set::intersection", []Type{TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinSetDifference(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("set::difference", `
return function(a, b) {
	if not ty::is_set(a) or not ty::is_set(b) {
		error $"attempted set::difference of values {repr(a)} and {repr(b)}";
	}

	let result = Set{};
	for x in a {
		if not b.contains(x) {
			set::insert(result.&, x);
		}
	}
	return result;
};
	`)

	return ctx.NewBuiltin("set::difference", []Type{TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinSetIntoIterator(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("set::into_iterator", `
return function(self) {
	let set_iterator = type extends iterator {
		.next = function.&(self) {
			if self.index >= self.elements.count() {
				return iterator::eoi();
			}
			let current = self.elements[self.index];
			self.index = self.index + 1;
			return current;
		},
	};
	return new set_iterator {
		.elements = vector::init(self),
		.index = 0,
	};
};
	`)

	return ctx.NewBuiltin("set::into_iterator", []Type{TVal(SET)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinSetIntoVector(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("set::into_vector", `
return function(self) {
	return self.into_iterator().into_vector();
};
	`)

	return ctx.NewBuiltin("set::into_vector", []Type{TVal(SET)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinSetIntoMap(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("set::into_map", `
return function(self) {
	return self.into_iterator().into_map();
};
	`)

	return ctx.NewBuiltin("set::into_map", []Type{TVal(SET)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinSetIntoSet(ctx *Context) Value {
	return ctx.NewBuiltin("set::into_set", []Type{TVal(SET)}, func(ctx *Context, arguments []Value) (Value, error) {
		return arguments[0].Copy(), nil
	})
}

func BuiltinAssert(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("assert", `
let assert = function(condition) {
	if not condition {
		error "assertion failure";
	}
};
return assert;
	`)

	return ctx.NewBuiltin("assert", []Type{TVal(BOOLEAN)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinTypeof(ctx *Context) Value {
	return ctx.NewBuiltin("typeof", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0]

		if value.Meta(ctx) == nil {
			return ctx.NewNull(), nil
		}

		return value.Meta(ctx), nil
	})
}

func BuiltinTypename(ctx *Context) Value {
	return ctx.NewBuiltin("typename", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewString(arguments[0].Typename()), nil
	})
}

func BuiltinRepr(ctx *Context) Value {
	return ctx.NewBuiltin("repr", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewStringf("%v", arguments[0]), nil
	})
}

func BuiltinDump(ctx *Context) Value {
	return ctx.NewBuiltin("dump", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, err := fmt.Fprintf(ctx.Stdout, "%v", arguments[0])
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return ctx.NewNull(), nil
	})
}

func BuiltinDumpln(ctx *Context) Value {
	return ctx.NewBuiltin("dumpln", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, err := fmt.Fprintf(ctx.Stdout, "%v\n", arguments[0])
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return ctx.NewNull(), nil
	})
}

func BuiltinPrint(ctx *Context) Value {
	return ctx.NewBuiltin("print", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		s, err := ctx.ValueIntoString(nil, arguments[0])
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintf(ctx.Stdout, "%s", s.data)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return ctx.NewNull(), nil
	})
}

func BuiltinPrintln(ctx *Context) Value {
	return ctx.NewBuiltin("println", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		s, err := ctx.ValueIntoString(nil, arguments[0])
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintf(ctx.Stdout, "%s\n", s.data)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return ctx.NewNull(), nil
	})
}

func BuiltinEprint(ctx *Context) Value {
	return ctx.NewBuiltin("eprint", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		s, err := ctx.ValueIntoString(nil, arguments[0])
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintf(ctx.Stderr, "%s", s.data)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return ctx.NewNull(), nil
	})
}

func BuiltinEprintln(ctx *Context) Value {
	return ctx.NewBuiltin("eprintln", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		s, err := ctx.ValueIntoString(nil, arguments[0])
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintf(ctx.Stderr, "%s\n", s.data)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return ctx.NewNull(), nil
	})
}

func BuiltinRange(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("range", `
let range_iterator = type extends iterator {
	"init": function(bgn, end) {
		if end < bgn {
			error $"end-of-range {repr(end)} is less than beginning-of-range {repr(bgn)}";
		}
		return new range_iterator {
			.cur = bgn,
			.end = end,
		};
	},
	"next": function.&(self) {
		if self.cur >= self.end {
			error null; # end-of-iteration
		}
		let result = self.cur;
		self.cur = self.cur + 1;
		return result;
	},
};
let range = function(bgn, end) {
	return range_iterator::init(bgn, end);
};
return range;
	`)

	return ctx.NewBuiltin("range", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMin(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("min", `
let min = function(a, b) {
	if a <= b or b == NaN {
		return a;
	}
	return b;
};
return min;
	`)

	return ctx.NewBuiltin("min", []Type{TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMax(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("max", `
let max = function(a, b) {
	if a >= b or a == NaN {
		return a;
	}
	return b;
};
return max;
	`)

	return ctx.NewBuiltin("max", []Type{TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

// XXX: Parse, don’t validate! Currently, this implementation validates an
// already parsed AST (1) to avoid duplicating parsing code, and (2) because it
// is unclear what the best architecture for breaking out comb encoding would be
// (separate parse mode? separate parser type?).
func combValidate(ctx *Context, expr AstExpression) error {
	validationError := func() error {
		found := reflect.TypeOf(expr).Elem().Name()
		if x, ok := expr.(*AstExpressionIdentifier); ok {
			found = x.Name.data
		}
		return NewError(expr.ExpressionLocation(), ctx.NewStringf("expected expression, found %s", found))
	}

	if _, ok := expr.(*AstExpressionNull); ok {
		return nil
	}

	if _, ok := expr.(*AstExpressionBoolean); ok {
		return nil
	}

	if _, ok := expr.(*AstExpressionNumber); ok {
		return nil
	}

	if _, ok := expr.(*AstExpressionString); ok {
		return nil
	}

	if x, ok := expr.(*AstExpressionVector); ok {
		for _, element := range x.Elements {
			if err := combValidate(ctx, element); err != nil {
				return err
			}
		}
		return nil
	}

	if x, ok := expr.(*AstExpressionMap); ok {
		for _, pair := range x.Elements {
			if err := combValidate(ctx, pair.Key); err != nil {
				return err
			}
			if err := combValidate(ctx, pair.Value); err != nil {
				return err
			}
		}
		return nil
	}

	if x, ok := expr.(*AstExpressionSet); ok {
		for _, element := range x.Elements {
			if err := combValidate(ctx, element); err != nil {
				return err
			}
		}
		return nil
	}

	if x, ok := expr.(*AstExpressionPositive); ok {
		if err := combValidate(ctx, x.Expression); err != nil {
			return err
		}
		if _, isNumber := x.Expression.(*AstExpressionNumber); !isNumber {
			return validationError()
		}
		return nil
	}

	if x, ok := expr.(*AstExpressionNegative); ok {
		if err := combValidate(ctx, x.Expression); err != nil {
			return err
		}
		if _, isNumber := x.Expression.(*AstExpressionNumber); !isNumber {
			return validationError()
		}
		return nil
	}

	return validationError()
}

func BuiltinCombDecode(ctx *Context) Value {
	return ctx.NewBuiltin("comb::decode", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		encoded := arguments[0].(*String)

		lexer := NewLexer(ctx, encoded.data, &SourceLocation{"comb::decode", 1})
		parser, err := NewParser(&lexer)
		if err != nil {
			return nil, err
		}
		expr, err := parser.ParseExpression()
		if err != nil {
			if e, ok := err.(ParseError); ok {
				return nil, NewError(e.Location, ctx.NewString(e.Error()))
			}
			return nil, err
		}
		if parser.currentToken.Kind != TOKEN_EOF {
			return nil, NewError(
				parser.currentToken.Location,
				ctx.NewStringf("expected %s, found %v", TOKEN_EOF, parser.currentToken),
			)
		}
		err = combValidate(ctx, expr)
		if err != nil {
			return nil, err
		}
		env := NewEnvironment(nil)
		result, err := expr.Eval(ctx, env)
		env.tryReuse()
		return result, err
	})
}

func BuiltinCombEncode(ctx *Context) Value {
	return ctx.NewBuiltin("comb::encode", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		var sb strings.Builder
		encoder := NewCombEncoder(&sb)
		err := arguments[0].CombEncode(encoder)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}

		return ctx.NewString(sb.String()), nil
	})
}

func BuiltinCombEncodeEx(ctx *Context) Value {
	return ctx.NewBuiltin("comb::encode_ex", []Type{TVal(ANY), TVal(MAP)}, func(ctx *Context, arguments []Value) (Value, error) {
		options := arguments[1].(*Map)
		var indent *string = nil // optional
		var separator string = ""
		for _, pair := range options.Pairs() {
			if k, ok := pair.Key.(*String); ok && k.data == "indent" {
				if v, ok := pair.Value.(*Number); ok {
					vInt, err := ValueAsSafeInteger(v)
					if err == nil && vInt >= 0 {
						empty := ""
						indent = &empty
						for _ = range vInt {
							*indent = *indent + " "
						}
						continue
					}
				}

				if v, ok := pair.Value.(*String); ok {
					indent = &v.data
					continue
				}

				return nil, NewError(nil, ctx.NewStringf("expected non-negative integer or string indent, received %v", pair.Value))
			}

			if k, ok := pair.Key.(*String); ok && k.data == "separator" {
				if v, ok := pair.Value.(*String); ok {
					separator = v.data
					continue
				}

				return nil, NewError(nil, ctx.NewStringf("expected string separator, received %v", pair.Value))
			}

			return nil, NewError(nil, ctx.NewStringf("unknown option %v", pair.Key))
		}

		var sb strings.Builder
		encoder := NewCombEncoder(&sb)
		encoder.Indent = indent
		encoder.Separator = separator
		err := arguments[0].CombEncode(encoder)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}

		return ctx.NewString(sb.String()), nil
	})
}

func BuiltinHtmlEscape(ctx *Context) Value {
	return ctx.NewBuiltin("html::escape", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		text := arguments[0].(*String)

		// Although &apos; is not a part of the HTML4 standard, this function
		// chooses to normalize on HTML5 rather than keep compatibility with
		// legacy browsers like IE.
		escaper := strings.NewReplacer(
			`&`, "&amp;",
			`'`, "&apos;",
			`"`, "&quot;",
			`<`, "&lt;",
			`>`, "&gt;",
		)

		return ctx.NewString(escaper.Replace(text.data)), nil
	})
}

func jsonDecodeFromTokens(ctx *Context, dec *json.Decoder) (Value, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}

	if t == nil {
		return ctx.NewNull(), nil
	}

	switch v := t.(type) {
	case bool:
		return ctx.NewBoolean(v), nil
	case float64:
		return ctx.NewNumber(v), nil
	case string:
		return ctx.NewString(v), nil
	case json.Delim:
		switch v {
		case '[':
			elements := []Value{}
			for dec.More() {
				element, err := jsonDecodeFromTokens(ctx, dec)
				if err != nil {
					return nil, err
				}
				elements = append(elements, element)
			}
			// consume the closing ']'
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return ctx.NewVector(elements)
		case '{':
			pairs := []MapPair{}
			for dec.More() {
				keyToken, err := dec.Token()
				if err != nil {
					return nil, err
				}
				keyStr, ok := keyToken.(string)
				if !ok {
					return nil, fmt.Errorf("expected string key in JSON object")
				}
				key := ctx.NewString(keyStr)
				value, err := jsonDecodeFromTokens(ctx, dec)
				if err != nil {
					return nil, err
				}
				pairs = append(pairs, MapPair{key, value})
			}
			// consume the closing '}'
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return ctx.NewMap(pairs)
		}
	}

	return nil, fmt.Errorf("cannot JSON-decode type %T", t)
}

func BuiltinJsonDecode(ctx *Context) Value {
	return ctx.NewBuiltin("json::decode", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		encoded := arguments[0].(*String)

		dec := json.NewDecoder(strings.NewReader(encoded.data))
		decoded, err := jsonDecodeFromTokens(ctx, dec)
		if err != nil {
			return nil, NewError(nil, ctx.NewStringf("cannot JSON-decode string %v", encoded))
		}

		// Check for trailing data after the first JSON value
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, NewError(nil, ctx.NewStringf("cannot JSON-decode string %v", encoded))
		}

		return decoded, nil
	})
}

// orderedMapMarshaler preserves key order when marshaling JSON,
// solving the non-deterministic map iteration of encoding/json.
type orderedMapMarshaler []orderedMapEntry

type orderedMapEntry struct {
	Key   string
	Value any
}

func (m orderedMapMarshaler) MarshalJSON() ([]byte, error) {
	var buf strings.Builder
	buf.WriteByte('{')
	for i, entry := range m {
		if i > 0 {
			buf.WriteByte(',')
		}
		keyBytes, err := json.Marshal(entry.Key)
		if err != nil {
			return nil, err
		}
		buf.Write(keyBytes)
		buf.WriteByte(':')
		valBytes, err := json.Marshal(entry.Value)
		if err != nil {
			return nil, err
		}
		buf.Write(valBytes)
	}
	buf.WriteByte('}')
	return []byte(buf.String()), nil
}

func jsonEncode(value Value) (any, error) {
	if _, ok := value.(*Null); ok {
		return nil, nil
	}

	if x, ok := value.(*Boolean); ok {
		if x.data {
			return true, nil
		}
		return false, nil
	}

	if x, ok := value.(*Number); ok {
		if math.IsNaN(x.data) || math.IsInf(x.data, 0) {
			return nil, fmt.Errorf("cannot JSON-encode value %v", value)
		}
		return x.data, nil
	}

	if x, ok := value.(*String); ok {
		if !utf8.Valid([]byte(x.data)) {
			return nil, fmt.Errorf("cannot JSON-encode string with invalid UTF-8 encoding %v", value)
		}
		return x.data, nil
	}

	if x, ok := value.(*Vector); ok {
		result := []any{}
		for _, element := range x.elements() {
			j, err := jsonEncode(element)
			if err != nil {
				return nil, err
			}
			result = append(result, j)
		}
		return result, nil
	}

	if x, ok := value.(*Map); ok {
		result := orderedMapMarshaler{}
		for _, pair := range x.Pairs() {
			_, ok := pair.Key.(*String)
			if !ok {
				return nil, fmt.Errorf("cannot JSON-encode map with key %v", pair.Key)
			}

			k, err := jsonEncode(pair.Key)
			if err != nil {
				return nil, err
			}
			v, err := jsonEncode(pair.Value)
			if err != nil {
				return nil, err
			}

			ks, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("unexpected string JSON-encoding %v", ks)
			}

			result = append(result, orderedMapEntry{ks, v})
		}
		return result, nil
	}

	return nil, fmt.Errorf("cannot JSON-encode value %v of type %s", value, value.Typename())
}

func BuiltinJsonEncode(ctx *Context) Value {
	return ctx.NewBuiltin("json::encode", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		j, err := jsonEncode(arguments[0])
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		encoded, err := json.Marshal(j)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return ctx.NewString(string(encoded)), nil
	})
}

func BuiltinMathIsNaN(ctx *Context) Value {
	return ctx.NewBuiltin("math::is_nan", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewBoolean(math.IsNaN(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathIsInf(ctx *Context) Value {
	return ctx.NewBuiltin("math::is_inf", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewBoolean(math.IsInf(arguments[0].(*Number).data, 0)), nil
	})
}

func BuiltinMathIsFinite(ctx *Context) Value {
	return ctx.NewBuiltin("math::is_finite", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0].(*Number)

		return ctx.NewBoolean(!math.IsInf(value.data, 0) && !math.IsNaN(value.data)), nil
	})
}

func BuiltinMathIsInteger(ctx *Context) Value {
	return ctx.NewBuiltin("math::is_integer", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0].(*Number)

		if math.IsInf(value.data, 0) || math.IsNaN(value.data) {
			return ctx.NewBoolean(false), nil
		}

		return ctx.NewBoolean(math.Trunc(value.data) == value.data), nil
	})
}

func BuiltinMathSign(ctx *Context) Value {
	return ctx.NewBuiltin("math::sign", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0].(*Number)

		if value.data > 0 {
			return ctx.NewNumber(+1), nil
		}
		if value.data < 0 {
			return ctx.NewNumber(-1), nil
		}
		if value.data == 0 {
			return ctx.NewNumber(math.Copysign(0, value.data)), nil
		}

		return ctx.NewNumber(math.NaN()), nil
	})
}

func BuiltinMathCopySign(ctx *Context) Value {
	return ctx.NewBuiltin("math::copy_sign", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0].(*Number)
		sign := arguments[1].(*Number)

		return ctx.NewNumber(math.Copysign(value.data, sign.data)), nil
	})
}

func BuiltinMathTrunc(ctx *Context) Value {
	return ctx.NewBuiltin("math::trunc", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Trunc(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathRound(ctx *Context) Value {
	return ctx.NewBuiltin("math::round", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Round(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathFloor(ctx *Context) Value {
	return ctx.NewBuiltin("math::floor", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Floor(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathCeil(ctx *Context) Value {
	return ctx.NewBuiltin("math::ceil", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Ceil(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAbs(ctx *Context) Value {
	return ctx.NewBuiltin("math::abs", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Abs(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathMod(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("math::mod", `
return function(n, divisor) {
	if n.is_finite() and divisor.is_inf() {
		if n == 0 {
			return math::copy_sign(0, divisor);
		}
		if math::sign(n) == math::sign(divisor) {
			return n;
		}
		return divisor;
	}
	return ((n % divisor) + divisor) % divisor;
};
	`)

	return ctx.NewBuiltin("math::mod", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMathRem(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("math::rem", `
return function(n, divisor) {
	return n % divisor;
};
	`)

	return ctx.NewBuiltin("math::rem", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMathExp(ctx *Context) Value {
	return ctx.NewBuiltin("math::exp", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Exp(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathExp2(ctx *Context) Value {
	return ctx.NewBuiltin("math::exp2", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Exp2(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathExp10(ctx *Context) Value {
	return ctx.NewBuiltin("math::exp10", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Pow(10, arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathLog(ctx *Context) Value {
	return ctx.NewBuiltin("math::log", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Log(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathLog2(ctx *Context) Value {
	return ctx.NewBuiltin("math::log2", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Log2(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathLog10(ctx *Context) Value {
	return ctx.NewBuiltin("math::log10", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Log10(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathPow(ctx *Context) Value {
	return ctx.NewBuiltin("math::pow", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Pow(arguments[0].(*Number).data, arguments[1].(*Number).data)), nil
	})
}

func BuiltinMathSqrt(ctx *Context) Value {
	return ctx.NewBuiltin("math::sqrt", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Sqrt(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathCbrt(ctx *Context) Value {
	return ctx.NewBuiltin("math::cbrt", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Cbrt(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathClamp(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("math::clamp", `
let clamp = function(value, min, max) {
	if min.is_nan() {
		error $"min is {min}";
	}
	if max.is_nan() {
		error $"max is {max}";
	}
	if min > max {
		error $"min > max ({min} > {max})";
	}
	if value.is_nan() {
		return NaN;
	}
	if value < min {
		return min;
	}
	if value > max {
		return max;
	}
	return value;
};
return clamp;
	`)

	return ctx.NewBuiltin("math::clamp", []Type{TVal(NUMBER), TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMathSin(ctx *Context) Value {
	return ctx.NewBuiltin("math::sin", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Sin(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathCos(ctx *Context) Value {
	return ctx.NewBuiltin("math::cos", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Cos(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathTan(ctx *Context) Value {
	return ctx.NewBuiltin("math::tan", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Tan(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAsin(ctx *Context) Value {
	return ctx.NewBuiltin("math::asin", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Asin(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAcos(ctx *Context) Value {
	return ctx.NewBuiltin("math::acos", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Acos(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAtan(ctx *Context) Value {
	return ctx.NewBuiltin("math::atan", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Atan(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAtan2(ctx *Context) Value {
	return ctx.NewBuiltin("math::atan2", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Atan2(arguments[0].(*Number).data, arguments[1].(*Number).data)), nil
	})
}

func BuiltinMathSinh(ctx *Context) Value {
	return ctx.NewBuiltin("math::sinh", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Sinh(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathCosh(ctx *Context) Value {
	return ctx.NewBuiltin("math::cosh", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Cosh(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathTanh(ctx *Context) Value {
	return ctx.NewBuiltin("math::tanh", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Tanh(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAsinh(ctx *Context) Value {
	return ctx.NewBuiltin("math::asinh", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Asinh(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAcosh(ctx *Context) Value {
	return ctx.NewBuiltin("math::acosh", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Acosh(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathAtanh(ctx *Context) Value {
	return ctx.NewBuiltin("math::atanh", []Type{TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewNumber(math.Atanh(arguments[0].(*Number).data)), nil
	})
}

func BuiltinMathSum(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("math::sum", `
let add = function(lhs, rhs) {
	return lhs + rhs;
};
return function(iterable) {
	return iterable.fold(0, add);
};
	`)

	return ctx.NewBuiltin("math::sum", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinMathProduct(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("math::product", `
	let multiply = function(lhs, rhs) {
		return lhs * rhs;
	};
	return function(iterable) {
		return iterable.fold(1, multiply);
	};
	`)

	return ctx.NewBuiltin("math::product", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinRandomSeed(ctx *Context) Value {
	return ctx.NewBuiltin("random::seed", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		seed := arguments[0].Hash()
		ctx.rng = rand.New(rand.NewPCG(seed, seed))
		return ctx.NewNull(), nil
	})
}

func BuiltinRandomInteger(ctx *Context) Value {
	return ctx.NewBuiltin("random::integer", []Type{TVal(NUMBER), TVal(NUMBER)}, func(ctx *Context, arguments []Value) (Value, error) {
		min := arguments[0].(*Number)
		if math.IsInf(min.data, 0) || math.IsNaN(min.data) || math.Trunc(min.data) != min.data {
			return nil, NewError(nil, ctx.NewStringf("expected integer lower bound, received %v", min))
		}

		max := arguments[1].(*Number)
		if math.IsInf(max.data, 0) || math.IsNaN(max.data) || math.Trunc(max.data) != max.data {
			return nil, NewError(nil, ctx.NewStringf("expected integer upper bound, received %v", max))
		}

		if min.data > max.data {
			return nil, NewError(nil, ctx.NewStringf("min > max (%v > %v)", min, max))
		}
		if min.data < float64(MIN_SAFE_INTEGER) || min.data > float64(MAX_SAFE_INTEGER) {
			return nil, NewError(nil, ctx.NewStringf("integer %v is outside the safe integer range", min))
		}
		if max.data < float64(MIN_SAFE_INTEGER) || max.data > float64(MAX_SAFE_INTEGER) {
			return nil, NewError(nil, ctx.NewStringf("integer %v is outside the safe integer range", max))
		}
		minInteger := int64(min.data)
		maxInteger := int64(max.data)

		return ctx.NewNumber(float64(ctx.rng.Int64N(maxInteger-minInteger+1) + minInteger)), nil
	})
}

func BuiltinReMatch(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("re::match", `
return function(s, r) {
	return regexp::match(r, s);
};
	`)

	return ctx.NewBuiltin("re::match", []Type{TVal(STRING), TVal(REGEXP)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinReMatchAll(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("re::match_all", `
return function(s, r) {
	return regexp::match_all(r, s);
};
	`)

	return ctx.NewBuiltin("re::match_all", []Type{TVal(STRING), TVal(REGEXP)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinReSplit(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("re::split", `
return function(s, r) {
	return regexp::split(r, s);
};
	`)

	return ctx.NewBuiltin("re::split", []Type{TVal(STRING), TVal(REGEXP)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinReReplace(ctx *Context) Value {
	function := ctx.NewValueFromSourceOrPanic("re::replace", `
return function(s, r, replacement) {
	return regexp::replace(r, s, replacement);
};
	`)

	return ctx.NewBuiltin("re::replace", []Type{TVal(STRING), TVal(REGEXP), TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		return CallBuiltinFromSource(ctx, function, arguments)
	})
}

func BuiltinTyIs(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is", []Type{TVal(ANY), TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0]
		ty := arguments[1]

		if _, ok := ty.(*Null); ok {
			return ctx.NewBoolean(value.Meta(ctx) == nil), nil
		}

		if tyMap, ok := ty.(*Map); ok && tyMap.IsImmutable() && tyMap.name != nil {
			return ctx.NewBoolean(value.Meta(ctx) == tyMap), nil
		}

		return nil, NewError(nil, ctx.NewStringf("expected null or map value created with the %s keyword, received %v", quote(TOKEN_TYPE), ty))
	})
}

func BuiltinTyIsNull(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_null", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Null)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsBoolean(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_boolean", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Boolean)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsNumber(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_number", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Number)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsString(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_string", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*String)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsRegexp(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_regexp", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Regexp)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsVector(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_vector", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Vector)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsMap(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_map", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Map)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsSet(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_set", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Set)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsReference(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_reference", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		_, ok := arguments[0].(*Reference)
		return ctx.NewBoolean(ok), nil
	})
}

func BuiltinTyIsFunction(ctx *Context) Value {
	return ctx.NewBuiltin("ty::is_function", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		if _, ok := arguments[0].(*Function); ok {
			return ctx.NewBoolean(true), nil
		}
		if _, ok := arguments[0].(*Builtin); ok {
			return ctx.NewBoolean(true), nil
		}
		return ctx.NewBoolean(false), nil
	})
}

func BuiltinUTF8IsValid(ctx *Context) Value {
	return ctx.NewBuiltin("utf8::is_valid", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		return ctx.NewBoolean(utf8.ValidString(arguments[0].(*String).data)), nil
	})
}

func BuiltinUTF8CodePoint(ctx *Context) Value {
	return ctx.NewBuiltin("utf8::code_point", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		s := arguments[0].(*String)
		if !utf8.ValidString(s.data) {
			return nil, NewError(nil, ctx.NewStringf("expected valid UTF-8 string, received %v", s))
		}

		r := []rune(s.data)
		if len(r) != 1 {
			return nil, NewError(nil, ctx.NewStringf("expected UTF-8 string with 1 code point, received %v with %v code points", s, len(r)))
		}

		return ctx.NewNumber(float64(r[0])), nil
	})
}

func BuiltinUTF8CodePoints(ctx *Context) Value {
	return ctx.NewBuiltin("utf8::code_points", []Type{TVal(STRING)}, func(ctx *Context, arguments []Value) (Value, error) {
		s := arguments[0].(*String)
		if !utf8.ValidString(s.data) {
			return nil, NewError(nil, ctx.NewStringf("expected valid UTF-8 string, received %v", s))
		}

		elements := []Value{}
		for _, n := range []rune(s.data) {
			elements = append(elements, ctx.NewNumber(float64(n)))
		}

		result, err := ctx.NewVector(elements)
		if err != nil {
			return nil, NewError(nil, ctx.NewString(err.Error()))
		}
		return result, nil
	})
}

func BuiltinUTF8String(ctx *Context) Value {
	return ctx.NewBuiltin("utf8::string", []Type{TVal(ANY)}, func(ctx *Context, arguments []Value) (Value, error) {
		value := arguments[0]

		if valueNumber, ok := value.(*Number); ok {
			n, err := ValueAsSafeInteger(valueNumber)
			if err != nil {
				return nil, NewError(nil, ctx.NewString(err.Error()))
			}
			if !(0 <= n && n <= utf8.MaxRune) {
				return nil, NewError(nil, ctx.NewStringf("expected Unicode code point, received out-of-range integer %#x", n))
			}
			r := rune(n)
			if !utf8.ValidRune(r) {
				return nil, NewError(nil, ctx.NewStringf("expected Unicode code point, received invalid code point %#x", n))
			}
			return ctx.NewString(string(r)), nil
		}

		if valueVector, ok := value.(*Vector); ok {
			runes := []rune{}
			for _, element := range valueVector.elements() {
				n, err := ValueAsSafeInteger(element)
				if err != nil {
					return nil, NewError(nil, ctx.NewString(err.Error()))
				}
				if !(0 <= n && n <= utf8.MaxRune) {
					return nil, NewError(nil, ctx.NewStringf("expected Unicode code point, received out-of-range integer %#x", n))
				}
				r := rune(n)
				if !utf8.ValidRune(r) {
					return nil, NewError(nil, ctx.NewStringf("expected Unicode code point, received invalid code point %#x", n))
				}
				runes = append(runes, r)
			}
			return ctx.NewString(string(runes)), nil
		}

		return nil, NewError(nil, ctx.NewStringf("expected Unicode code point or vector of Unicode code points, received %v", value))
	})
}
