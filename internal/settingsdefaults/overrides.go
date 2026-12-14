package settingsdefaults

import (
	"bytes"
	"encoding/json"
	"reflect"
)

// Overrides keeps only edited leaves. Arrays are single settings. A value
// explicitly changed back to the current default remains an override.
type Overrides map[string]any

func Fields(value any) (Overrides, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var fields Overrides
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	err = dec.Decode(&fields)
	return fields, err
}

func (o Overrides) Changed(before, after Overrides) Overrides {
	result := Overrides{}
	for k, v := range o {
		result[k] = v
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			delete(result, k)
		}
	}
	for k, v := range after {
		if reflect.DeepEqual(before[k], v) {
			continue
		}
		if child, ok := v.(map[string]any); ok {
			prev, _ := before[k].(map[string]any)
			existing, _ := o[k].(map[string]any)
			result[k] = map[string]any(Overrides(existing).Changed(prev, child))
		} else {
			result[k] = v
		}
	}
	return result
}

// Apply copies only explicitly submitted leaves from the validated settings.
// Presence matters even when a submitted value equals the embedded default.
func (o Overrides) Apply(selected, after Overrides) Overrides {
	result := Overrides{}
	for k, v := range o {
		result[k] = v
	}
	for k, field := range selected {
		v, ok := after[k]
		if !ok {
			continue
		}
		if child, ok := v.(map[string]any); ok {
			mask, _ := field.(map[string]any)
			existing, _ := o[k].(map[string]any)
			result[k] = map[string]any(Overrides(existing).Apply(mask, child))
		} else {
			result[k] = v
		}
	}
	return result
}
