/*
Copyright 2026 Paperclip Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/paperclipinc/openclaw-operator/internal/resources"
	"github.com/paperclipinc/openclaw-operator/internal/third_party/json5"
)

// normalizeExternalConfig converts JSON5 before any logic that reads the configuration as JSON.
func normalizeExternalConfig(data []byte, format string) ([]byte, error) {
	if format != resources.ConfigFormatJSON5 || len(data) == 0 {
		return data, nil
	}
	value, err := json5.Parse(data)
	if err != nil {
		return nil, err
	}
	config, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("config must be an object")
	}
	return json.Marshal(jsonCompatibleValue(config))
}

// Match the previous JSON5 CLI conversion, which serialized non-finite
// numbers as null through JSON.stringify.
func jsonCompatibleValue(value any) any {
	switch value := value.(type) {
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil
		}
	case map[string]any:
		for key, child := range value {
			value[key] = jsonCompatibleValue(child)
		}
	case []any:
		for index, child := range value {
			value[index] = jsonCompatibleValue(child)
		}
	}
	return value
}
