package v1alpha1

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A field carrying `+kubebuilder:default` has a contract with the API server:
// the default is applied to any field ABSENT from the submitted object. So a
// defaulted field whose Go zero value is dropped by the encoder cannot express
// that zero value at all — the operator writes it, the encoder drops it, and
// admission puts the default back. The value does not fail to apply; it is
// replaced by a different one, with no error anywhere.
//
// Measured on this API before the fix (go1.27.1, encoding/json):
//
//	GNodeBSpec{Replicas: 0}             -> {"image":…}            replicas re-defaulted to 1
//	GPUResourceSpec{Count: 0}           -> {"type":…}             count re-defaulted to 1
//	PHYConfig{MaxUEs: 0}                -> {"bandwidth":…}        maxUEs re-defaulted to 32
//	RANSecurityPolicySpec{all controls off} -> {}                 scanning/isolation/monitoring
//	                                                              re-defaulted to true, CVSS to 7.0
//
// `replicas: 0` is how a gNodeB is drained for maintenance and `{}` is how a
// policy says "enforce nothing"; both came back as the opposite.
//
// Two field shapes satisfy the contract:
//
//	no omitempty          the zero value always serializes
//	pointer + omitempty   nil is the absent state, and a non-nil pointer to the
//	                      zero value still serializes (see MaxCVSSScore, which
//	                      additionally needs nil to mean "not requested")
//
// This guard reads the markers out of types.go rather than restating them, so a
// field that gains a default later is covered without editing a list here.

// defaultedField is one `+kubebuilder:default` field as declared in types.go.
type defaultedField struct {
	Struct    string
	Field     string
	JSONKey   string
	OmitEmpty bool
	Pointer   bool
}

// parseDefaultedFields walks types.go and returns every struct field whose doc
// comment carries a +kubebuilder:default marker. Reading the AST (not a regexp
// over the whole file) is what keeps the marker bound to the field it decorates:
// a marker in a package comment or inside an unrelated comment block is not a
// field and never reaches the result.
func parseDefaultedFields(t *testing.T) []defaultedField {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "types.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse types.go: %v", err)
	}

	var out []defaultedField
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return true
		}
		for _, f := range st.Fields.List {
			if f.Doc == nil || len(f.Names) == 0 {
				continue
			}
			hasDefault := false
			for _, c := range f.Doc.List {
				if strings.Contains(c.Text, "+kubebuilder:default") {
					hasDefault = true
				}
			}
			if !hasDefault {
				continue
			}
			var tag string
			if f.Tag != nil {
				unquoted, err := strconv.Unquote(f.Tag.Value)
				if err != nil {
					t.Fatalf("%s.%s: unquote tag %s: %v", ts.Name.Name, f.Names[0].Name, f.Tag.Value, err)
				}
				tag = reflect.StructTag(unquoted).Get("json")
			}
			parts := strings.Split(tag, ",")
			key := parts[0]
			if key == "" {
				t.Fatalf("%s.%s carries +kubebuilder:default but has no json name; the guard cannot locate it in the encoded object",
					ts.Name.Name, f.Names[0].Name)
			}
			omit := false
			for _, o := range parts[1:] {
				if o == "omitempty" {
					omit = true
				}
			}
			_, isPtr := f.Type.(*ast.StarExpr)
			out = append(out, defaultedField{
				Struct: ts.Name.Name, Field: f.Names[0].Name,
				JSONKey: key, OmitEmpty: omit, Pointer: isPtr,
			})
		}
		return true
	})
	return out
}

// zeroValues maps every struct that owns a defaulted field to a zero value of
// that struct, so the round-trip half below can encode it. The closure in
// TestDefaultedFieldsSerializeTheirZeroValue fails when the AST reports a struct
// this map does not list, so a new defaulted field in a new struct cannot be
// discovered by the marker half and skipped by the behavioural half.
func zeroValues() map[string]any {
	return map[string]any{
		"GNodeBSpec":            GNodeBSpec{},
		"GPUResourceSpec":       GPUResourceSpec{},
		"PHYConfig":             PHYConfig{},
		"RANSecurityPolicySpec": RANSecurityPolicySpec{},
	}
}

// TestDefaultedFieldsDeclareASerializableShape is the marker half: every
// defaulted field must be a non-omitempty value or a pointer.
func TestDefaultedFieldsDeclareASerializableShape(t *testing.T) {
	fields := parseDefaultedFields(t)
	if len(fields) == 0 {
		t.Fatal("parsed zero +kubebuilder:default fields out of types.go — the guard would pass vacuously; the marker spelling or the parse has rotted")
	}
	t.Logf("checking %d defaulted fields", len(fields))
	for _, f := range fields {
		if f.OmitEmpty && !f.Pointer {
			t.Errorf("%s.%s (json %q) carries +kubebuilder:default AND omitempty on a value type: "+
				"its Go zero value is dropped by the encoder, so the API server sees the field as absent "+
				"and re-applies the default. Drop omitempty (add // +optional to keep the CRD field optional) "+
				"or make the field a pointer.", f.Struct, f.Field, f.JSONKey)
		}
	}
}

// TestDefaultedFieldsSerializeTheirZeroValue is the behavioural half: the tag
// shape above is a claim about the encoder, so it is checked against the
// encoder. A value field's key must be present in a zero-valued struct's JSON;
// a pointer field's key must be absent when nil (that is what nil is for) and
// present when it points at the zero value.
func TestDefaultedFieldsSerializeTheirZeroValue(t *testing.T) {
	fields := parseDefaultedFields(t)
	zeros := zeroValues()

	// Closure: every struct the markers live in must have a zero value here.
	declared := map[string]bool{}
	for _, f := range fields {
		declared[f.Struct] = true
	}
	var uncovered []string
	for s := range declared {
		if _, ok := zeros[s]; !ok {
			uncovered = append(uncovered, s)
		}
	}
	sort.Strings(uncovered)
	if len(uncovered) > 0 {
		t.Fatalf("%v own defaulted fields but have no zero value in zeroValues(); the marker check covers them and this behavioural check silently would not", uncovered)
	}
	// Inverse closure: a struct listed here that owns no defaulted field is a
	// stale entry claiming a check that is not running.
	for s := range zeros {
		if !declared[s] {
			t.Errorf("zeroValues() lists %q but types.go gives it no +kubebuilder:default field; the entry asserts nothing — remove it or restore the marker", s)
		}
	}

	for _, f := range fields {
		raw, err := json.Marshal(zeros[f.Struct])
		if err != nil {
			t.Fatalf("marshal zero %s: %v", f.Struct, err)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal %s: %v", f.Struct, err)
		}
		_, present := obj[f.JSONKey]
		switch {
		case f.Pointer && present:
			t.Errorf("%s.%s is a pointer but its key %q appears in a zero-valued struct; nil must encode as absent so the API server can apply the default",
				f.Struct, f.Field, f.JSONKey)
		case !f.Pointer && !present:
			t.Errorf("%s.%s: key %q is missing from the zero-valued struct %s — the API server would re-apply +kubebuilder:default over the operator's zero value. Encoded: %s",
				f.Struct, f.Field, f.JSONKey, f.Struct, raw)
		}
	}
}

// TestMaxCVSSScorePointerSerializesZero pins the half a nil pointer cannot
// show: the only reason MaxCVSSScore is a pointer is so that a ceiling of 0 —
// "admit nothing carrying a scored vulnerability", the strictest value the API
// accepts — survives encoding AND stays distinguishable from a spec nobody
// populated. Both directions are asserted, because a pointer that encoded 0 as
// absent would reintroduce the original defect through a new shape.
func TestMaxCVSSScorePointerSerializesZero(t *testing.T) {
	zero := 0.0
	raw, err := json.Marshal(RANSecurityPolicySpec{MaxCVSSScore: &zero})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"maxCVSSScore":0`) {
		t.Errorf("a ceiling of 0 encoded as %s; it must appear so admission does not replace it with the 7.0 default", raw)
	}
	raw, err = json.Marshal(RANSecurityPolicySpec{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "maxCVSSScore") {
		t.Errorf("an unset ceiling encoded as %s; nil must be absent so the CRD default applies", raw)
	}
}

// TestRANSecurityPolicySpecDeepCopyDoesNotAliasMaxCVSSScore checks the pointer
// is deep-copied. zz_generated.deepcopy.go is hand-maintained here (the
// controller-gen on this machine, v0.22.0, emits a file that does not compile —
// see the Makefile note), so the aliasing it would otherwise guarantee is
// asserted rather than assumed: a shallow copy would let a controller mutating
// its working copy reach into the informer cache.
func TestRANSecurityPolicySpecDeepCopyDoesNotAliasMaxCVSSScore(t *testing.T) {
	v := 7.0
	orig := RANSecurityPolicySpec{MaxCVSSScore: &v, AllowedRegistries: []string{"nvcr.io/"}}
	cp := orig.DeepCopy()
	if cp.MaxCVSSScore == nil {
		t.Fatal("DeepCopy dropped MaxCVSSScore")
	}
	if cp.MaxCVSSScore == orig.MaxCVSSScore {
		t.Fatal("DeepCopy aliased MaxCVSSScore: both specs share one *float64, so mutating the copy mutates the cached original")
	}
	*cp.MaxCVSSScore = 1.0
	if *orig.MaxCVSSScore != 7.0 {
		t.Errorf("mutating the copy changed the original to %v", *orig.MaxCVSSScore)
	}
}
