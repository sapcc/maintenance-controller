// SPDX-FileCopyrightText: 2020 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

package impl

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	v1 "github.com/cobaltcore-dev/openstack-hypervisor-operator/api/v1"
	"github.com/sapcc/ucfgwrap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sapcc/maintenance-controller/plugin"
)

// CheckHypervisor is a check plugin, which checks properties of the hypervisor status CRO of the node.
type CheckHypervisor struct {
	Fields map[string]any
}

func (i *CheckHypervisor) OnTransition(params plugin.Parameters) error {
	return nil
}

// New creates a new CheckHypervisor instance with the given config.
func (i *CheckHypervisor) New(config *ucfgwrap.Config) (plugin.Checker, error) {
	conf := struct {
		Fields map[string]any `config:",inline"`
	}{}
	if err := config.Unpack(&conf); err != nil {
		return nil, err
	}

	mappedFields, err := mapToStructFields(conf.Fields, reflect.TypeFor[v1.HypervisorStatus]())
	if err != nil {
		return nil, err
	}
	return &CheckHypervisor{mappedFields}, nil
}

func (i *CheckHypervisor) ID() string {
	return "checkHypervisor"
}

// Check checks whether the hypervisor is evicted.
func (i *CheckHypervisor) Check(params plugin.Parameters) (plugin.CheckResult, error) {
	var hypervisor v1.Hypervisor
	if err := params.Client.Get(params.Ctx, types.NamespacedName{Name: params.Node.Name}, &hypervisor); err != nil {
		return plugin.Failed(nil), err
	}

	for key, value := range i.Fields {
		s := reflect.ValueOf(&hypervisor.Status).Elem()
		f := s.FieldByName(key)
		if !f.IsValid() {
			return plugin.Failed(nil), fmt.Errorf("field %s not found in Hypervisor status", key)
		}

		switch v := value.(type) {
		case bool:
			if f.Bool() != v {
				return plugin.Failed(nil), nil
			}
		case string:
			if f.String() != v {
				return plugin.Failed(nil), nil
			}
		case []string:
			fieldSlice, ok := reflect.TypeAssert[[]string](f)
			if !ok {
				return plugin.Failed(nil), fmt.Errorf("field %s is not of type []string", key)
			}
			if !slices.Equal(fieldSlice, v) {
				return plugin.Failed(nil), nil
			}
		case int:
			fieldInt, ok := reflect.TypeAssert[int](f)
			if !ok {
				return plugin.Failed(nil), fmt.Errorf("field %s is not of type int", key)
			}
			if fieldInt != v {
				return plugin.Failed(nil), nil
			}
		default:
			return plugin.Failed(nil), fmt.Errorf("unsupported field type %T for field %s", value, key)
		}
	}

	return plugin.Passed(nil), nil
}

// HypervisorCondition is a check plugin that checks if a hypervisor
// has a certain status for a defined condition. When GroupBy is set,
// it checks that at most MaxFailing other hypervisors in the same group
// fail to match the condition.
type HypervisorCondition struct {
	Type       string
	Status     string
	GroupBy    []string
	MaxFailing int
}

// New creates a new HypervisorCondition instance with the given config.
func (c *HypervisorCondition) New(config *ucfgwrap.Config) (plugin.Checker, error) {
	conf := struct {
		Type       string   `config:"type" validate:"required"`
		Status     string   `config:"status" validate:"required"`
		GroupBy    []string `config:"groupBy"`
		MaxFailing int      `config:"maxFailing"`
	}{}
	if err := config.Unpack(&conf); err != nil {
		return nil, err
	}
	return &HypervisorCondition{
		Type:       conf.Type,
		Status:     conf.Status,
		GroupBy:    conf.GroupBy,
		MaxFailing: conf.MaxFailing,
	}, nil
}

func (c *HypervisorCondition) ID() string {
	return "hypervisorCondition"
}

// Check asserts that the given status matches the specified condition.
func (c *HypervisorCondition) Check(params plugin.Parameters) (plugin.CheckResult, error) {
	if len(c.GroupBy) > 0 {
		return c.checkGroup(params)
	}

	var hypervisor v1.Hypervisor
	if err := params.Client.Get(params.Ctx, types.NamespacedName{Name: params.Node.Name}, &hypervisor); err != nil {
		return plugin.Failed(nil), err
	}

	for _, condition := range hypervisor.Status.Conditions {
		if condition.Type == c.Type {
			info := map[string]any{"current": condition.Status, "expected": c.Status}
			return plugin.CheckResult{Passed: condition.Status == metav1.ConditionStatus(c.Status), Info: info}, nil
		}
	}
	return plugin.FailedWithReason(fmt.Sprintf("condition %s not present", c.Type)), nil
}

func (c *HypervisorCondition) checkGroup(params plugin.Parameters) (plugin.CheckResult, error) {
	matchingLabels := client.MatchingLabels{}
	consideredLabels := make([]string, 0, len(c.GroupBy))
	if params.Node != nil {
		for _, groupLabel := range c.GroupBy {
			if groupValue, ok := params.Node.Labels[groupLabel]; ok && groupValue != "" {
				matchingLabels[groupLabel] = groupValue
				consideredLabels = append(consideredLabels, fmt.Sprintf("%s=%s", groupLabel, groupValue))
			}
		}
	}

	var listOpts []client.ListOption
	if len(matchingLabels) > 0 {
		listOpts = append(listOpts, matchingLabels)
	}

	var hypervisorList v1.HypervisorList
	if err := params.Client.List(params.Ctx, &hypervisorList, listOpts...); err != nil {
		return plugin.Failed(nil), err
	}

	info := map[string]any{
		"scope":      "all hypervisors in the cluster",
		"expected":   c.Status,
		"maxFailing": c.MaxFailing,
	}
	if len(consideredLabels) > 0 {
		info["scope"] = fmt.Sprintf("hypervisors matching the %s label selector", strings.Join(consideredLabels, ","))
	}

	var currentNodeName string
	if params.Node != nil {
		currentNodeName = params.Node.Name
	}

	failing := 0
	for i := range hypervisorList.Items {
		hv := &hypervisorList.Items[i]
		if hv.Name == currentNodeName {
			continue
		}
		if !c.matches(hv) {
			failing++
		}
	}

	info["failing"] = failing
	if failing > c.MaxFailing {
		return plugin.Failed(info), nil
	}
	return plugin.Passed(info), nil
}

func (c *HypervisorCondition) matches(hv *v1.Hypervisor) bool {
	if c.Type == v1.ConditionTypeReady &&
		c.Status == string(metav1.ConditionTrue) &&
		hv.Spec.Maintenance != v1.MaintenanceUnset {
		return false
	}
	for _, condition := range hv.Status.Conditions {
		if condition.Type == c.Type {
			return condition.Status == metav1.ConditionStatus(c.Status)
		}
	}
	return false
}

func (c *HypervisorCondition) OnTransition(params plugin.Parameters) error {
	return nil
}

// AlterHypervisor is a trigger plugin, which can alter properties of the hypervisor CRO of the node.
type AlterHypervisor struct {
	Fields *map[string]any
}

// New creates a new AlterHypervisor instance with the given config.
func (a *AlterHypervisor) New(config *ucfgwrap.Config) (plugin.Trigger, error) {
	// Config is based on a string map because we need to know exactly which fields to alter at runtime.
	conf := struct {
		Fields map[string]any `config:",inline"`
	}{}
	if err := config.Unpack(&conf); err != nil {
		return nil, err
	}

	mappedFields, err := mapToStructFields(conf.Fields, reflect.TypeFor[v1.HypervisorSpec]())
	if err != nil {
		return nil, err
	}
	return &AlterHypervisor{&mappedFields}, nil
}

func (a *AlterHypervisor) ID() string {
	return "alterHypervisor"
}

// Trigger Alters the Maintenance field of the hypervisor Spec.
func (a *AlterHypervisor) Trigger(params plugin.Parameters) error {
	var hypervisor v1.Hypervisor
	// Use RetryOnConflict to handle potential update conflicts since Hypervisor object is managed by multiple
	// controllers
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := params.Client.Get(params.Ctx, types.NamespacedName{Name: params.Node.Name}, &hypervisor); err != nil {
			return err
		}

		orig := hypervisor.DeepCopy()
		s := reflect.ValueOf(&hypervisor.Spec).Elem()
		for key, value := range *a.Fields {
			f := s.FieldByName(key)
			if !f.IsValid() {
				return fmt.Errorf("field %s not found in Hypervisor spec", key)
			}
			if !f.CanSet() {
				return fmt.Errorf("cannot set field %s in Hypervisor spec", key)
			}

			switch v := value.(type) {
			case bool:
				// check if the field is a bool
				if f.Kind() != reflect.Bool {
					return fmt.Errorf("field %s is not of type bool, expected %s", key, f.Type().String())
				}
				f.SetBool(v)
			case string:
				// check if the field is a string
				if f.Kind() != reflect.String {
					return fmt.Errorf("field %s is not of type string, expected %s", key, f.Type().String())
				}
				f.SetString(v)
			case []string:
				// check if the field is a []string
				if f.Kind() != reflect.Slice || f.Type().Elem().Kind() != reflect.String {
					return fmt.Errorf("field %s is not of type []string, expected %s", key, f.Type().String())
				}
				f.Set(reflect.ValueOf(v))
			default:
				return fmt.Errorf("unsupported field type %T for field %s", value, key)
			}
		}

		return params.Client.Patch(params.Ctx, &hypervisor, client.MergeFrom(orig))
	})
}

// mapToStructFields maps the provided fields to the struct field names based on the json tags.
func mapToStructFields(fields map[string]any, t reflect.Type) (map[string]any, error) {
	// Validate that all provided fields exist in HypervisorSpec and map json tag names to struct field names
	var jsonToStructField = make(map[string]string, t.NumField())
	for f := range t.Fields() {
		jsonName, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		jsonToStructField[jsonName] = f.Name
	}

	var structFields = make(map[string]any, len(fields))
	for key, value := range fields {
		if _, ok := jsonToStructField[key]; !ok {
			return nil, fmt.Errorf("field %s not found in %s", key, t.Name())
		}

		// compare type of fields[key] with the field value type
		structFieldName := jsonToStructField[key]
		structField, _ := t.FieldByName(structFieldName)
		if reflect.TypeOf(value) != structField.Type {
			return nil, fmt.Errorf("field %s has incorrect type: expected %s, got %s",
				key, structField.Type, reflect.TypeOf(value))
		}

		// map to struct field name
		structFields[structFieldName] = value
	}

	return structFields, nil
}
