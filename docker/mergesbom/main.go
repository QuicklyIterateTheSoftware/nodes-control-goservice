// Command mergesbom prints the SBOM of a program (CycloneDX, JSON) with that of another one which is a file in it.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "mergesbom <program.json> <inner.json> [<inner2.json>...]")
		os.Exit(2)
	}
	out, err := os.ReadFile(os.Args[1])
	for _, path := range os.Args[2:] {
		if err != nil {
			break
		}
		var inner []byte
		inner, err = os.ReadFile(path)
		if err == nil {
			out, err = merge(out, inner)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_, _ = os.Stdout.Write(out)
}

type object = map[string]any

// merge keeps the outer document as it is, and adds what only the inner one has: its program, the components and their dependencies.
func merge(outer, inner []byte) ([]byte, error) {
	var a, b object
	if err := json.Unmarshal(outer, &a); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(inner, &b); err != nil {
		return nil, err
	}
	of := func(doc object) (object, error) {
		meta, _ := doc["metadata"].(object)
		c, _ := meta["component"].(object)
		if ref, _ := c["bom-ref"].(string); ref == "" {
			return nil, errors.New("an SBOM names no program")
		}
		return c, nil
	}
	program, err := of(a)
	if err != nil {
		return nil, err
	}
	other, err := of(b)
	if err != nil {
		return nil, err
	}
	same := program["bom-ref"] == other["bom-ref"] // of the module instead of the program
	list := func(doc object, name string) []any { all, _ := doc[name].([]any); return all }
	add := func(name, key string, more []any) {
		all, known := list(a, name), map[any]bool{}
		for _, one := range all {
			known[one.(object)[key]] = true
		}
		for _, one := range more {
			if o, ok := one.(object); ok && !known[o[key]] {
				known[o[key]] = true
				all = append(all, o)
			}
		}
		a[name] = all
	}
	if !same {
		add("components", "bom-ref", []any{other})
	}
	add("components", "bom-ref", list(b, "components"))
	add("dependencies", "ref", list(b, "dependencies"))
	for _, one := range list(a, "dependencies") {
		if d := one.(object); d["ref"] == program["bom-ref"] && !same {
			d["dependsOn"] = append(list(d, "dependsOn"), other["bom-ref"])
		}
	}
	return json.MarshalIndent(a, "", "  ")
}
