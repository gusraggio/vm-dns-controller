package envtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	dnsv1alpha1 "github.com/gusraggio/vm-dns-controller/pkg/apis/externaldns.k8s.io/v1alpha1"
	"github.com/gusraggio/vm-dns-controller/test/envtest/testenv"
)

// fill builds a value for every field the schema defines, so that a field our Go type lacks shows up as a diff.
func fill(s apiextensionsv1.JSONSchemaProps) any {
	switch s.Type {
	case "object":
		out := map[string]any{}
		for name, p := range s.Properties {
			out[name] = fill(p)
		}
		if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
			out["k"] = fill(*s.AdditionalProperties.Schema)
		}
		return out
	case "array":
		return []any{fill(*s.Items.Schema)}
	case "string":
		if len(s.Enum) > 0 {
			var v string
			if err := json.Unmarshal(s.Enum[0].Raw, &v); err != nil {
				panic(err)
			}
			return v
		}
		return "a"
	case "integer":
		if s.Minimum != nil && *s.Minimum > 1 {
			return int64(*s.Minimum)
		}
		return int64(1)
	case "boolean":
		return true
	}
	panic(fmt.Sprintf("schema type %q is not handled", s.Type))
}

// roundTrip decodes the stored spec and status into into, refusing fields it lacks, and checks that encoding it
// again gives the stored bytes back.
func roundTrip(stored map[string]any, into any) error {
	want, err := json.Marshal(map[string]any{"spec": stored["spec"], "status": stored["status"]})
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(want))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	got, err := json.Marshal(into)
	if err != nil {
		return err
	}
	var a, b any
	_ = json.Unmarshal(want, &a)
	_ = json.Unmarshal(got, &b)
	if !reflect.DeepEqual(a, b) {
		return fmt.Errorf("round trip changed the object:\n stored %s\n   typed %s", want, got)
	}
	return nil
}

func TestDNSEndpointTypesRoundTripAgainstTheCRD(t *testing.T) {
	testenv.SkipUnlessAvailable(t)
	raw, err := os.ReadFile(testenv.CRDPath(testenv.DNSEndpointCRD))
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(raw, &crd))
	require.Len(t, crd.Spec.Versions, 1)
	props := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties

	ns := newNamespace(t, "")
	gvr := schema.GroupVersionResource{Group: "externaldns.k8s.io", Version: "v1alpha1", Resource: "dnsendpoints"}
	dyn, err := dynamic.NewForConfig(shared.Cfg)
	require.NoError(t, err)

	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "externaldns.k8s.io/v1alpha1",
		"kind":       "DNSEndpoint",
		"metadata":   map[string]any{"name": "full", "namespace": ns},
		"spec":       fill(props["spec"]),
	}}
	created, err := dyn.Resource(gvr).Namespace(ns).Create(context.Background(), obj, metav1.CreateOptions{FieldValidation: "Strict"})
	require.NoError(t, err)
	created.Object["status"] = fill(props["status"])
	stored, err := dyn.Resource(gvr).Namespace(ns).UpdateStatus(context.Background(), created, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, stored.Object["status"], "the CRD has a status to round trip")

	var typed struct {
		Spec   dnsv1alpha1.DNSEndpointSpec   `json:"spec"`
		Status dnsv1alpha1.DNSEndpointStatus `json:"status"`
	}
	require.NoError(t, roundTrip(stored.Object, &typed))
}

// The check above must be able to fail: a type that lacks a field the CRD defines is caught.
func TestRoundTripCatchesAFieldTheTypeLacks(t *testing.T) {
	stored := map[string]any{
		"spec":   map[string]any{"endpoints": []any{map[string]any{"dnsName": "a", "newField": "x"}}},
		"status": map[string]any{},
	}
	var typed struct {
		Spec   dnsv1alpha1.DNSEndpointSpec   `json:"spec"`
		Status dnsv1alpha1.DNSEndpointStatus `json:"status"`
	}
	err := roundTrip(stored, &typed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "newField")
}
