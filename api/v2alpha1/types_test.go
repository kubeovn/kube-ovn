package v2alpha1

import (
	"errors"
	"io"
	"os"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestChartKindsRegistered(t *testing.T) {
	s := runtime.NewScheme()
	if err := AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("../../charts/fabric/crds/network.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := yaml.NewYAMLOrJSONDecoder(f, 4096)
	known := s.KnownTypes(GroupVersion)
	seen := map[string]bool{}
	for {
		var crd struct {
			Spec struct {
				Group    string
				Names    struct{ Kind, ListKind string }
				Versions []struct {
					Name            string
					Served, Storage bool
				}
			}
		}
		err := dec.Decode(&crd)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		spec := crd.Spec
		kind := spec.Names.Kind
		if spec.Group != GroupVersion.Group || len(spec.Versions) != 1 || !spec.Versions[0].Served ||
			!spec.Versions[0].Storage || spec.Versions[0].Name != GroupVersion.Version {
			t.Fatalf("unexpected API version for %s: %+v", kind, spec)
		}
		if seen[kind] || known[kind] == nil || known[spec.Names.ListKind] == nil {
			t.Fatalf("duplicate or unregistered API kinds: %+v", spec.Names)
		}
		items, ok := known[spec.Names.ListKind].FieldByName("Items")
		if !ok || items.Type != reflect.SliceOf(known[kind]) {
			t.Fatalf("%s must contain []%s", spec.Names.ListKind, kind)
		}
		seen[kind], seen[spec.Names.ListKind] = true, true
	}
	for kind, typ := range known {
		if typ.PkgPath() == reflect.TypeFor[Network]().PkgPath() && !seen[kind] {
			t.Errorf("%s missing from chart", kind)
		}
	}
}
