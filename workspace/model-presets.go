package workspace

import (
	_ "embed"
	"fmt"
	"net/url"
	"strings"

	"github.com/SmilingXinyi/agent-engine/workspace/protocol"
)

//go:embed model-presets.yaml
var modelPresetsYAML []byte

type modelServicePreset struct {
	Default bool                   `json:"default"`
	BaseURL string                 `json:"baseURL"`
	APIType string                 `json:"apiType"`
	Models  map[string]modelPreset `json:"models"`
}

type modelPreset struct {
	ContextWindow   int `json:"contextWindow"`
	MaxOutputTokens int `json:"maxOutputTokens"`
}

func resolveModelConfig(config protocol.Config) (protocol.Config, error) {
	services, err := loadModelServicePresets()
	if err != nil {
		return config, err
	}
	return resolveModelConfigWithPresets(config, services)
}

func loadModelServicePresets() (map[string]modelServicePreset, error) {
	var services map[string]modelServicePreset
	if err := protocol.DecodeYAML(modelPresetsYAML, &services); err != nil {
		return nil, fmt.Errorf("parse built-in model presets: %w", err)
	}
	for name, service := range services {
		endpoint, err := url.Parse(service.BaseURL)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || service.APIType == "" {
			return nil, fmt.Errorf("invalid built-in model service %q", name)
		}
		for model, preset := range service.Models {
			if preset.ContextWindow <= 0 || preset.MaxOutputTokens < 0 || preset.MaxOutputTokens > preset.ContextWindow {
				return nil, fmt.Errorf("invalid built-in preset for model %q in service %q", model, name)
			}
		}
	}
	return services, nil
}

func (service modelServicePreset) matchesEndpoint(baseURL string) bool {
	configured, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	endpoint, err := url.Parse(service.BaseURL)
	return err == nil && strings.EqualFold(configured.Scheme, endpoint.Scheme) && strings.EqualFold(configured.Host, endpoint.Host)
}

func resolveModelConfigWithPresets(config protocol.Config, services map[string]modelServicePreset) (protocol.Config, error) {
	explicitCompression, explicitAPIType := config.Compression != nil, config.APIType != ""
	config = config.WithDefaults()
	var service modelServicePreset
	var preset modelPreset
	var matches int
	var defaults int
	for _, candidate := range services {
		model, exists := candidate.Models[config.Model]
		if !exists || (explicitAPIType && config.APIType != candidate.APIType) {
			continue
		}
		if config.BaseURL != "" && !candidate.matchesEndpoint(config.BaseURL) {
			continue
		}
		matches++
		if candidate.Default {
			defaults++
		}
		if service.BaseURL == "" || candidate.Default {
			service, preset = candidate, model
		}
	}
	if matches > 1 && (config.BaseURL != "" || defaults != 1) {
		return config, fmt.Errorf("multiple built-in presets match model %q; specify a unique baseURL and apiType", config.Model)
	}
	if service.BaseURL == "" {
		return config, nil
	}
	if config.BaseURL == "" {
		config.BaseURL = service.BaseURL
	}
	config.APIType = service.APIType
	if config.Compression != nil && !explicitCompression {
		config.Compression.ContextWindow = preset.ContextWindow
	}
	if preset.MaxOutputTokens > 0 && config.MaxOutputTokens != nil && *config.MaxOutputTokens > preset.MaxOutputTokens {
		return config, fmt.Errorf("maxOutputTokens for %q must be at most %d", config.Model, preset.MaxOutputTokens)
	}
	return config, nil
}

func turnModelPresets(config protocol.Config, services map[string]modelServicePreset) (map[string]modelPreset, error) {
	presets := make(map[string]modelPreset)
	for _, service := range services {
		if config.APIType != service.APIType || !service.matchesEndpoint(config.BaseURL) {
			continue
		}
		for model, preset := range service.Models {
			if preset.MaxOutputTokens > 0 && config.MaxOutputTokens != nil && *config.MaxOutputTokens > preset.MaxOutputTokens {
				continue
			}
			if _, exists := presets[model]; exists {
				return nil, fmt.Errorf("multiple built-in presets match model %q on the configured service", model)
			}
			presets[model] = preset
		}
	}
	return presets, nil
}
