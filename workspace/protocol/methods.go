package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	aiprot "github.com/SmilingXinyi/agent-engine/ai-sdk/protocol"
	compressionprot "github.com/SmilingXinyi/agent-engine/compression/protocol"
)

// DecodeJSON rejects unknown fields, extra documents and null, retaining JSON
// numbers in protocol extension maps without a float64 round trip.
func DecodeJSON(content []byte, target any) error {
	if bytes.Equal(bytes.TrimSpace(content), []byte("null")) {
		return fmt.Errorf("expected a JSON object, got null")
	}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("expected exactly one JSON document")
	}
	return nil
}

func (config Config) Validate() error {
	if strings.TrimSpace(config.Model) == "" {
		return fmt.Errorf("model is required")
	}
	return config.ValidateSettings()
}

// ValidateSettings checks settings before a host resolves its default model.
func (config Config) ValidateSettings() error {
	if err := config.LoopMode.Validate(); err != nil {
		return err
	}
	if config.MaxSteps < 0 || config.MaxHistoryRounds < 0 {
		return fmt.Errorf("workspace step and history limits must be nonnegative")
	}
	if config.TurnTimeoutSeconds < 0 || int64(config.TurnTimeoutSeconds) > math.MaxInt64/int64(time.Second) {
		return fmt.Errorf("turnTimeoutSeconds must be nonnegative and fit time.Duration")
	}
	if config.MaxOutputTokens != nil && *config.MaxOutputTokens <= 0 {
		return fmt.Errorf("maxOutputTokens must be positive")
	}
	if config.ReasoningEffort != "" && strings.TrimSpace(config.ReasoningEffort) == "" {
		return fmt.Errorf("reasoningEffort must not be blank")
	}
	if config.Compression != nil {
		return config.Compression.Validate()
	}
	return nil
}

func (mode LoopMode) Validate() error {
	switch mode {
	case "", LoopSingle, LoopDual:
		return nil
	default:
		return fmt.Errorf("unsupported loopMode %q (choose single or dual)", mode)
	}
}

// WithDefaults returns a snapshot. It does not mutate process environment.
func (config Config) WithDefaults() Config {
	if config.LoopMode == "" {
		config.LoopMode = LoopSingle
	}
	if config.MaxOutputTokens != nil {
		limit := *config.MaxOutputTokens
		config.MaxOutputTokens = &limit
	}
	if config.MaxSteps == 0 {
		config.MaxSteps = 200
	}
	if config.MaxHistoryRounds == 0 {
		config.MaxHistoryRounds = 64
	}
	switch {
	case config.DisableCompression:
		config.Compression = nil
	case config.Compression == nil:
		keepRecentRounds := 4
		config.Compression = &compressionprot.Config{
			ContextWindow:    32768,
			TriggerPercent:   75,
			KeepRecentRounds: &keepRecentRounds,
			MaxRecentRounds:  8,
		}
	default:
		compression := config.Compression.Clone()
		config.Compression = &compression
	}
	return config
}

func (config Config) Reasoning() *aiprot.ReasoningOptions {
	if config.ReasoningEffort == "" {
		return nil
	}
	return &aiprot.ReasoningOptions{Effort: config.ReasoningEffort}
}
