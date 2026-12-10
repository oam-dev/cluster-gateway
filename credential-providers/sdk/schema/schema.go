// Package schema validates per-cluster provider config against an OpenAPI v3
// schema with optional CEL rules, the way the Kubernetes API server validates
// custom resources.
package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	celgo "github.com/google/cel-go/cel"
	celast "github.com/google/cel-go/common/ast"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel/model"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
)

// Validator checks config JSON against a compiled schema. It is safe for concurrent use.
type Validator struct {
	schema     validation.SchemaValidator
	structural *structuralschema.Structural
	cel        *cel.Validator
}

// Compile parses an OpenAPI v3 schema whose root type is object and compiles its CEL rules.
// It fails on a keyword it would not enforce: an unknown key at any depth, or a CEL rule using oldSelf.
func Compile(schemaJSON []byte) (*Validator, error) {
	var v1 apiextensionsv1.JSONSchemaProps
	if err := json.Unmarshal(schemaJSON, &v1); err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
	}
	var raw any
	if err := json.Unmarshal(schemaJSON, &raw); err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
	}
	if err := checkKeys(raw, field.NewPath("schema")); err != nil {
		return nil, err
	}
	if v1.Type != "object" {
		return nil, fmt.Errorf("schema root type must be object, got %q", v1.Type)
	}
	var props apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(&v1, &props, nil); err != nil {
		return nil, fmt.Errorf("convert schema: %w", err)
	}
	sv, _, err := validation.NewSchemaValidator(&props)
	if err != nil {
		return nil, fmt.Errorf("build schema validator: %w", err)
	}
	structural, err := structuralschema.NewStructural(&props)
	if err != nil {
		return nil, fmt.Errorf("build structural schema: %w", err)
	}
	// cel.NewValidator keeps compile errors private until Validate runs, so check the rules here.
	if err := compileRules(structural, field.NewPath("schema")); err != nil {
		return nil, err
	}
	return &Validator{
		schema:     sv,
		structural: structural,
		cel:        cel.NewValidator(structural, false, celconfig.PerCallLimit),
	}, nil
}

// compileRules builds each node's CEL type with isResourceRoot=false, as cel.NewValidator does.
func compileRules(s *structuralschema.Structural, path *field.Path) error {
	// The runtime validator neither compiles nor enforces rules under allOf, anyOf, oneOf or not.
	if junctorHasRules(s.ValueValidation) {
		return fmt.Errorf("%s: x-kubernetes-validations under allOf, anyOf, oneOf or not are not supported", path)
	}
	results, err := cel.Compile(s, model.SchemaDeclType(s, false), celconfig.PerCallLimit,
		environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()), cel.NewExpressionsEnvLoader())
	if err != nil {
		return fmt.Errorf("%s: compile CEL rules: %w", path, err)
	}
	for i, r := range results {
		if r.Error != nil {
			return fmt.Errorf("%s: CEL rule %d: %s", path.Child("x-kubernetes-validations"), i, r.Error.Detail)
		}
		if r.MessageExpressionError != nil {
			return fmt.Errorf("%s: CEL messageExpression %d: %s", path.Child("x-kubernetes-validations"), i, r.MessageExpressionError.Detail)
		}
	}
	// There is never an old object here, so a rule using oldSelf would never run.
	for i, r := range s.XValidations {
		if usesOldSelf(r.Rule) || usesOldSelf(r.MessageExpression) {
			return fmt.Errorf("%s: CEL rule %d uses oldSelf, which is not supported", path.Child("x-kubernetes-validations"), i)
		}
	}
	for _, k := range sortedKeys(s.Properties) {
		p := s.Properties[k]
		if err := compileRules(&p, path.Child("properties", k)); err != nil {
			return err
		}
	}
	if s.Items != nil {
		if err := compileRules(s.Items, path.Child("items")); err != nil {
			return err
		}
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Structural != nil {
		return compileRules(s.AdditionalProperties.Structural, path.Child("additionalProperties"))
	}
	return nil
}

// schemaKeys are the keys JSONSchemaProps knows, and ruleKeys the keys of one
// x-kubernetes-validations entry; json.Unmarshal silently drops any other.
var (
	schemaKeys = jsonKeys(reflect.TypeFor[apiextensionsv1.JSONSchemaProps]())
	ruleKeys   = jsonKeys(reflect.TypeFor[apiextensionsv1.ValidationRule]())
)

func jsonKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		keys[name] = true
	}
	return keys
}

// checkKeys rejects unknown keys in the schema v and in every schema nested in it. It walks the raw
// JSON because items, additionalProperties and friends decode with their own json.Unmarshal, so
// DisallowUnknownFields on the root would not reach them.
func checkKeys(v any, path *field.Path) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil // a boolean or a list of names where a schema may also appear
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if !schemaKeys[k] {
			return fmt.Errorf("%s: unknown schema keyword %q", path, k)
		}
	}
	rules, _ := m["x-kubernetes-validations"].([]any)
	for i, r := range rules {
		rule, _ := r.(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(rule)) {
			if !ruleKeys[k] {
				return fmt.Errorf("%s: unknown CEL rule field %q", path.Child("x-kubernetes-validations").Index(i), k)
			}
		}
	}
	// Each of these holds a schema or a list of schemas.
	for _, k := range []string{"items", "additionalProperties", "additionalItems", "allOf", "anyOf", "oneOf", "not"} {
		if err := checkKeysIn(m[k], path.Child(k)); err != nil {
			return err
		}
	}
	// Each of these maps names to a schema (or, for dependencies, a list of names).
	for _, k := range []string{"properties", "patternProperties", "definitions", "dependencies"} {
		named, _ := m[k].(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(named)) {
			if err := checkKeysIn(named[name], path.Child(k, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkKeysIn(v any, path *field.Path) error {
	list, ok := v.([]any)
	if !ok {
		return checkKeys(v, path)
	}
	for i, e := range list {
		if err := checkKeys(e, path.Index(i)); err != nil {
			return err
		}
	}
	return nil
}

// usesOldSelf reports whether the CEL expression refers to oldSelf. It is called only after the
// expression compiled.
func usesOldSelf(expr string) bool {
	if expr == "" {
		return false
	}
	ast, iss := oldSelfEnv.Parse(expr)
	if iss.Err() != nil {
		return false
	}
	found := false
	celast.PreOrderVisit(ast.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		found = found || (e.Kind() == celast.IdentKind && e.AsIdent() == cel.OldScopedVarName)
	}))
	return found
}

var oldSelfEnv = func() *celgo.Env {
	env, err := celgo.NewEnv()
	if err != nil {
		panic(err)
	}
	return env
}()

func junctorHasRules(v *structuralschema.ValueValidation) bool {
	if v == nil {
		return false
	}
	nested := append(append(append([]structuralschema.NestedValueValidation{}, v.AllOf...), v.AnyOf...), v.OneOf...)
	if v.Not != nil {
		nested = append(nested, *v.Not)
	}
	for i := range nested {
		if nestedHasRules(&nested[i]) {
			return true
		}
	}
	return false
}

func nestedHasRules(n *structuralschema.NestedValueValidation) bool {
	if n == nil {
		return false
	}
	if len(n.XValidations) > 0 || junctorHasRules(&n.ValueValidation) || nestedHasRules(n.Items) || nestedHasRules(n.AdditionalProperties) {
		return true
	}
	for k := range n.Properties {
		p := n.Properties[k]
		if nestedHasRules(&p) {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]structuralschema.Structural) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Validate checks configJSON against the schema and its CEL rules.
func (v *Validator) Validate(configJSON []byte) error {
	var obj interface{}
	if err := utiljson.Unmarshal(configJSON, &obj); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	if _, ok := obj.(map[string]interface{}); !ok {
		return errors.New("config must be a JSON object")
	}
	errs := validation.ValidateCustomResource(field.NewPath("config"), obj, v.schema)
	if len(errs) == 0 && v.cel != nil {
		errs, _ = v.cel.Validate(context.Background(), field.NewPath("config"), v.structural, obj, nil, celconfig.RuntimeCELCostBudget)
	}
	if len(errs) == 0 {
		return nil
	}
	// Sort so the same config always yields the same message.
	sort.Slice(errs, func(i, j int) bool { return errs[i].Error() < errs[j].Error() })
	return errs.ToAggregate()
}
