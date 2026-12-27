package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	runtimeprot "github.com/SmilingXinyi/agent-engine/workspace/protocol"
	"gopkg.in/yaml.v3"
)

// DecodeJSON rejects unknown fields, extra documents and null, retaining JSON
// numbers in protocol extension maps without a float64 round trip.
func DecodeJSON(content []byte, target any) error {
	return runtimeprot.DecodeJSON(content, target)
}

// DecodeYAML uses the existing configuration schema and validation hooks after
// decoding one YAML mapping. Runtime state continues to use DecodeJSON.
func DecodeYAML(content []byte, target any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	var document any
	if err := decoder.Decode(&document); err != nil {
		return err
	}
	if _, ok := document.(map[string]any); !ok {
		return fmt.Errorf("expected a YAML mapping")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("expected exactly one YAML document")
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return err
	}
	return DecodeJSON(encoded, target)
}

// ReadYAMLConfig reads a real configuration file and reports legacy filenames
// only when the corresponding YAML file is absent.
func ReadYAMLConfig(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		legacy := strings.TrimSuffix(path, filepath.Ext(path)) + ".json"
		if _, legacyErr := os.Lstat(legacy); legacyErr == nil {
			return nil, fmt.Errorf("convert %s to YAML and save it as %s", legacy, path)
		} else if !errors.Is(legacyErr, os.ErrNotExist) {
			return nil, legacyErr
		}
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("configuration must be a regular file: %s", path)
	}
	return os.ReadFile(path)
}

func LoadConfig(path string) (Config, error) {
	content, err := ReadYAMLConfig(path)
	if err != nil {
		return Config{}, fmt.Errorf("read workspace config: %w", err)
	}
	var config Config
	if err := DecodeYAML(content, &config); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return config, config.Validate()
}

func (config Config) Validate() error {
	if config.ModelMaxRetries != nil && *config.ModelMaxRetries < 0 {
		return fmt.Errorf("modelMaxRetries must be nonnegative")
	}
	if config.APIType != "" && config.APIType != "chat_completions" && config.APIType != "responses_api" {
		return fmt.Errorf("unsupported apiType %q", config.APIType)
	}
	if strings.ContainsAny(config.APIKeyEnv, "=\x00") {
		return fmt.Errorf("invalid API key environment variable name")
	}
	return config.Runtime().ValidateSettings()
}

// Runtime translates local settings without reading the process environment.
func (config Config) Runtime() runtimeprot.Config {
	return runtimeprot.Config{
		Model: config.Model, LoopMode: runtimeprot.LoopMode(config.LoopMode), ReasoningEffort: config.ReasoningEffort,
		ProviderOptions: config.ProviderOptions, MaxOutputTokens: config.MaxOutputTokens,
		MaxSteps: config.MaxSteps, MaxHistoryRounds: config.MaxHistoryRounds, TurnTimeoutSeconds: config.TurnTimeoutSeconds,
		Compression: config.Compression, DisableCompression: config.DisableCompression,
	}
}

func (mode LoopMode) Validate() error { return runtimeprot.LoopMode(mode).Validate() }

// WithDefaults returns a snapshot. It does not mutate process environment.
func (config Config) WithDefaults() Config {
	if config.LoopMode == "" {
		config.LoopMode = LoopSingle
	}
	if config.Model == "" {
		config.Model = os.Getenv("AGENT_MODEL")
		if config.Model == "" {
			config.Model = os.Getenv("AGENT_LLM_MODEL")
		}
	}
	if config.BaseURL == "" {
		config.BaseURL = os.Getenv("AGENT_LLM_BASE_URL")
	}
	if config.APIType == "" {
		config.APIType = "chat_completions"
	}
	if config.ModelMaxRetries == nil {
		retries := 2
		config.ModelMaxRetries = &retries
	}
	resolved := config.Runtime().WithDefaults()
	config.MaxOutputTokens, config.MaxSteps = resolved.MaxOutputTokens, resolved.MaxSteps
	config.MaxHistoryRounds, config.Compression = resolved.MaxHistoryRounds, resolved.Compression
	return config
}

func (mode ApprovalMode) Validate() error {
	switch mode {
	case "", ApprovalWrites, ApprovalAll, ApprovalAuto:
		return nil
	default:
		return fmt.Errorf("invalid approval mode %q: expected writes, all or auto", mode)
	}
}

func (config Config) Reasoning() *aiprot.ReasoningOptions {
	return config.Runtime().Reasoning()
}
