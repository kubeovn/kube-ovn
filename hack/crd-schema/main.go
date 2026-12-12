package main

import (
	_ "embed"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"

	yaml "sigs.k8s.io/yaml/goyaml.v2"
)

//go:embed validations.yaml
var validationsYAML []byte

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: crd-schema <generated CRD directory>")
	}

	if err := applyValidations(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func applyValidations(path string) (err error) {
	var validations map[string]map[string]map[string]any
	if err := yaml.UnmarshalStrict(validationsYAML, &validations); err != nil {
		return err
	}
	addAddressValidations(validations)

	dir, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()

	for _, resource := range slices.Sorted(maps.Keys(validations)) {
		if err := apply(dir, resource, validations[resource]); err != nil {
			return fmt.Errorf("%s: %w", resource, err)
		}
	}
	return nil
}

func apply(dir *os.Root, resource string, validations map[string]map[string]any) error {
	file := "kubeovn.io_" + resource + ".yaml"
	data, err := dir.ReadFile(file)
	if err != nil {
		return err
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		return err
	}
	spec, _ := document["spec"].(map[any]any)
	versions, _ := spec["versions"].([]any)
	if len(versions) == 0 {
		return errors.New("no generated CRD versions")
	}
	for _, entry := range versions {
		version, _ := entry.(map[any]any)
		schema, _ := version["schema"].(map[any]any)
		root, _ := schema["openAPIV3Schema"].(map[any]any)
		for path, rules := range validations {
			field, err := schemaField(root, path)
			if err != nil {
				return fmt.Errorf("version %v: %w", version["name"], err)
			}
			for key, value := range rules {
				field[key] = value
			}
		}
	}

	body, err := yaml.Marshal(document)
	if err != nil {
		return err
	}
	return dir.WriteFile(file, append([]byte("---\n"), body...), 0o644)
}

func schemaField(root map[any]any, path string) (map[any]any, error) {
	node := root
	for part := range strings.SplitSeq(path, ".") {
		name, list := strings.CutSuffix(part, "[]")
		properties, _ := node["properties"].(map[any]any)
		node, _ = properties[name].(map[any]any)
		if list {
			node, _ = node["items"].(map[any]any)
		}
		if node == nil {
			return nil, fmt.Errorf("missing schema field %s at %s", path, part)
		}
	}
	return node, nil
}
