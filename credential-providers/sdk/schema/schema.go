// Package schema validates per-cluster provider config against an OpenAPI v3
// schema with optional CEL rules, the way the Kubernetes API server validates
// custom resources.
package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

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
func Compile(schemaJSON []byte) (*Validator, error) {
	var v1 apiextensionsv1.JSONSchemaProps
	if err := json.Unmarshal(schemaJSON, &v1); err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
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
