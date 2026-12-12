package main

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/cedar2025/xboard-node/internal/cert"
	"github.com/cedar2025/xboard-node/internal/config"
	"github.com/cedar2025/xboard-node/internal/kernel"
	"github.com/cedar2025/xboard-node/internal/kernel/singbox"
	"github.com/cedar2025/xboard-node/internal/kernel/xray"
	"github.com/cedar2025/xboard-node/internal/service"
)

func checkLocalFiles(input io.Reader) error {
	var nodes []config.LocalFileSettings
	if err := json.NewDecoder(input).Decode(&nodes); err != nil {
		return fmt.Errorf("invalid local file settings: %w", err)
	}
	return validateLocalSettings(nodes)
}
func validateLocalSettings(nodes []config.LocalFileSettings) error {
	for _, node := range nodes {
		_, configured, err := cert.PreviewMaterial(node.Cert)
		if err != nil {
			return fmt.Errorf("instance %s node %d certificate: %w", node.Instance, node.NodeID, err)
		}
		path := node.Kernel.CustomConfig
		var custom map[string]any
		if path != "" {
			custom, err = kernel.ReadCustomConfig(path)
			if custom == nil && err == nil {
				custom = map[string]any{}
			}
		} else if !node.Kernel.HasCustomSettings() && node.Standalone == nil {
			continue
		}
		if err == nil && node.Standalone != nil {
			if err := service.ValidateStandaloneFields(node.Kernel, node.Standalone, custom, configured); err != nil {
				return fmt.Errorf("instance %s standalone.node: %w", node.Instance, err)
			}
		}
		if err == nil && !node.SyntaxOnly {
			if node.Kernel.Type == "xray" {
				err = xray.CheckCustomConfig(node.Kernel, custom)
			} else {
				err = singbox.CheckCustomConfig(node.Kernel, custom, node.Standalone, node.UnknownWorkingDir)
			}
		}
		if err != nil {
			if path == "" {
				return fmt.Errorf("instance %s node %d inline kernel configuration: %w", node.Instance, node.NodeID, err)
			}
			return fmt.Errorf("instance %s node %d kernel.custom_config %q: %w", node.Instance, node.NodeID, path, err)
		}
	}
	return nil
}
