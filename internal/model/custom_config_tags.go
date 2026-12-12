package model

import (
	"fmt"
	"os"
	"strings"

	"github.com/cedar2025/xboard-node/internal/config"
)

type outboundTagSource struct {
	Tag    string
	Source string
}

func collectAdditionalOutboundTagSources(path string, rawOutbounds []map[string]any, custom map[string]any) ([]outboundTagSource, error) {
	sources := collectRawOutboundTagSources(rawOutbounds)
	var customSources []outboundTagSource
	var err error
	if custom != nil {
		customSources, err = parsedOutboundTags(custom)
	} else {
		customSources, err = collectCustomConfigOutboundTagSources(path)
	}
	if err != nil {
		return nil, err
	}
	sources = append(sources, customSources...)
	return sources, nil
}

func collectRawOutboundTagSources(outbounds []map[string]any) []outboundTagSource {
	if len(outbounds) == 0 {
		return nil
	}
	sources := make([]outboundTagSource, 0, len(outbounds))
	for i, outbound := range outbounds {
		tag, _ := outbound["tag"].(string)
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		sources = append(sources, outboundTagSource{Tag: tag, Source: fmt.Sprintf("kernel.custom_outbound[%d]", i)})
	}
	return sources
}

func collectCustomConfigOutboundTagSources(path string) ([]outboundTagSource, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read custom config %q: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}

	decoded, err := config.DecodeCustomConfig(data)
	if err != nil {
		return nil, err
	}
	return parsedOutboundTags(decoded)
}

func parsedOutboundTags(decoded map[string]any) ([]outboundTagSource, error) {
	items, ok := config.CustomConfigObjects(decoded["outbounds"])
	if !ok {
		return nil, nil
	}
	sources := make([]outboundTagSource, 0, len(items))
	for i, item := range items {
		tag, _ := item["tag"].(string)
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		sources = append(sources, outboundTagSource{Tag: tag, Source: fmt.Sprintf("kernel.custom_config.outbounds[%d]", i)})
	}
	return sources, nil
}

func validateOutboundTagCollisions(structured []OutboundConfig, additional []outboundTagSource) error {
	seen := make(map[string]string, len(additional))
	for _, source := range additional {
		key := strings.ToLower(strings.TrimSpace(source.Tag))
		if key == "" {
			continue
		}
		if prev, exists := seen[key]; exists {
			return fmt.Errorf("%s.tag duplicates %q from %s", source.Source, source.Tag, prev)
		}
		seen[key] = source.Source
	}
	for i, outbound := range structured {
		key := strings.ToLower(strings.TrimSpace(outbound.Tag))
		if key == "" {
			continue
		}
		if prev, exists := seen[key]; exists {
			return fmt.Errorf("custom_outbounds[%d].tag duplicates %q from %s", i, outbound.Tag, prev)
		}
	}
	return nil
}

func additionalTagNames(sources []outboundTagSource) []string {
	if len(sources) == 0 {
		return nil
	}
	tags := make([]string, 0, len(sources))
	for _, source := range sources {
		tags = append(tags, source.Tag)
	}
	return tags
}
