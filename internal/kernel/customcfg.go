package kernel

import (
	"fmt"
	"os"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/nlog"
)

// LoadCustomConfig reads a custom config file (JSON or YAML) and returns it
// as a generic map. Returns nil if path is empty or file does not exist.
func LoadCustomConfig(path string) (map[string]any, error) {
	if path == "" {
		return nil, nil
	}

	result, err := ReadCustomConfig(path)
	if os.IsNotExist(err) {
		nlog.Core().Warn("custom config file not found, skipping", "path", path)
		return nil, nil
	}
	return result, err
}

// ReadCustomConfig requires a readable regular file for a configured path.
func ReadCustomConfig(path string) (map[string]any, error) {
	data, err := config.ReadRegularFile(path)
	if err != nil {
		return nil, err
	}

	if len(data) == 0 {
		return nil, nil
	}

	result, err := config.DecodeCustomConfig(data)
	if err != nil {
		return nil, err
	}

	for _, path := range []string{"outbounds", "endpoints", "route.rules", "route.rule_set", "routing.rules", "dns.rules"} {
		var value any = result
		for _, part := range strings.Split(path, ".") {
			object, ok := value.(map[string]any)
			if !ok {
				value = nil
				break
			}
			value = object[part]
		}
		if value == nil {
			continue
		}
		items, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("%s must be a list", path)
		}
		for i, item := range items {
			if _, ok := item.(map[string]any); !ok {
				return nil, fmt.Errorf("%s[%d] must be an object", path, i)
			}
		}
	}
	nlog.Core().Info("loaded custom config", "path", path, "keys", mapKeys(result))
	return result, nil
}

// MergeRouteList preserves panel-before-local order without aliasing the input slices.
func MergeRouteList(panel, local []map[string]any) []map[string]any {
	rules := make([]map[string]any, 0, len(panel)+len(local))
	rules = append(rules, panel...)
	return append(rules, local...)
}

// MergeAppendList appends items from src list into dst, returning the merged list.
// Each item is converted to map[string]any for JSON-marshal compatibility.
func MergeAppendList(dst []map[string]any, srcRaw any) []map[string]any {
	srcList, ok := config.CustomConfigObjects(srcRaw)
	if !ok {
		return dst
	}
	return append(dst, srcList...)
}

// MergePrependList prepends items from src list before dst items.
func MergePrependList(dst []map[string]any, srcRaw any) []map[string]any {
	srcList, ok := config.CustomConfigObjects(srcRaw)
	if !ok {
		return dst
	}
	return append(srcList, dst...)
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
