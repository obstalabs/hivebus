package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// WO-35: how far an observed capability is believed
type CapabilityTrustLevel string

// WO-35: seen, then validated, then approved
const (
	CapabilityTrustObserved  CapabilityTrustLevel = "observed"
	CapabilityTrustValidated CapabilityTrustLevel = "validated"
	CapabilityTrustTrusted   CapabilityTrustLevel = "trusted"
)

// WO-35: validation accepts only listed levels
var validCapabilityTrustLevels = []CapabilityTrustLevel{
	CapabilityTrustObserved,
	CapabilityTrustValidated,
	CapabilityTrustTrusted,
}

// WO-35: how much harm misuse could do
type CapabilityRiskLevel string

// WO-35: the risk grades
const (
	CapabilityRiskLow    CapabilityRiskLevel = "low"
	CapabilityRiskMedium CapabilityRiskLevel = "medium"
	CapabilityRiskHigh   CapabilityRiskLevel = "high"
)

// WO-35: validation accepts only listed grades
var validCapabilityRiskLevels = []CapabilityRiskLevel{
	CapabilityRiskLow,
	CapabilityRiskMedium,
	CapabilityRiskHigh,
}

// TaskResultFinalPayload is the optional structured payload Hivebus can inspect
// when deriving capability observations from a completed lease result.
// WO-35: optional result fields that show which tools were used
type TaskResultFinalPayload struct {
	Status    string   `json:"status,omitempty"`
	Summary   string   `json:"summary,omitempty"`
	ToolsUsed []string `json:"tools_used,omitempty"`
}

// DiscoveredCapability describes the operator-facing state of one inferred
// worker capability derived from completed work.
// WO-35: what an operator reviews before trusting a capability
type DiscoveredCapability struct {
	WorkerID         string               `json:"worker_id"`
	CapabilityID     string               `json:"capability_id"`
	Requirements     []string             `json:"requirements,omitempty"`
	RiskLevel        CapabilityRiskLevel  `json:"risk_level"`
	TrustLevel       CapabilityTrustLevel `json:"trust_level"`
	ObservationCount int                  `json:"observation_count"`
	SuccessCount     int                  `json:"success_count"`
	FirstObservedAt  time.Time            `json:"first_observed_at"`
	LastObservedAt   time.Time            `json:"last_observed_at"`
	ApprovedBy       string               `json:"approved_by,omitempty"`
	ApprovedAt       *time.Time           `json:"approved_at,omitempty"`
	PendingApproval  bool                 `json:"pending_approval"`
	Decayed          bool                 `json:"decayed"`
	LastObservedTool string               `json:"last_observed_tool,omitempty"`
}

// WO-35: the same tool is counted once
func (p TaskResultFinalPayload) NormalizedTools() []string {
	seen := make(map[string]struct{}, len(p.ToolsUsed))
	normalized := make([]string, 0, len(p.ToolsUsed))
	for _, tool := range p.ToolsUsed {
		tool = strings.TrimSpace(tool)
		if tool == "" {
			continue
		}
		if _, exists := seen[tool]; exists {
			continue
		}
		seen[tool] = struct{}{}
		normalized = append(normalized, tool)
	}
	return normalized
}

// WO-35: a result counts as success unless its status says it failed
func (p TaskResultFinalPayload) Successful() bool {
	switch strings.ToLower(strings.TrimSpace(p.Status)) {
	case "", "done", "success", "succeeded", "completed", "ok":
		return true
	case "failed", "failure", "error":
		return false
	default:
		return true
	}
}

// WO-35: results without this structure remain valid
func ParseTaskResultFinalPayload(raw json.RawMessage) (TaskResultFinalPayload, error) {
	if len(raw) == 0 {
		return TaskResultFinalPayload{}, nil
	}

	var payload TaskResultFinalPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return TaskResultFinalPayload{}, err
	}

	return payload, nil
}

// WO-35: a trusted record must show its approval
func (c DiscoveredCapability) Validate() error {
	switch {
	case strings.TrimSpace(c.WorkerID) == "":
		return errors.New("worker_id is required")
	case strings.TrimSpace(c.CapabilityID) == "":
		return errors.New("capability_id is required")
	case !slices.Contains(validCapabilityRiskLevels, c.RiskLevel):
		return fmt.Errorf("unsupported risk_level %q", c.RiskLevel)
	case !slices.Contains(validCapabilityTrustLevels, c.TrustLevel):
		return fmt.Errorf("unsupported trust_level %q", c.TrustLevel)
	case c.ObservationCount < 0:
		return errors.New("observation_count must be zero or positive")
	case c.SuccessCount < 0:
		return errors.New("success_count must be zero or positive")
	case c.SuccessCount > c.ObservationCount:
		return errors.New("success_count must not exceed observation_count")
	case c.FirstObservedAt.IsZero():
		return errors.New("first_observed_at is required")
	case c.LastObservedAt.IsZero():
		return errors.New("last_observed_at is required")
	case c.LastObservedAt.Before(c.FirstObservedAt):
		return errors.New("last_observed_at must not be before first_observed_at")
	}

	seen := make(map[string]struct{}, len(c.Requirements))
	for _, requirement := range c.Requirements {
		requirement = strings.TrimSpace(requirement)
		if requirement == "" {
			return errors.New("requirements contains an empty requirement")
		}
		if _, exists := seen[requirement]; exists {
			return fmt.Errorf("duplicate requirement %q", requirement)
		}
		seen[requirement] = struct{}{}
	}

	if c.TrustLevel == CapabilityTrustTrusted {
		if strings.TrimSpace(c.ApprovedBy) == "" {
			return errors.New("trusted capability requires approved_by")
		}
		if c.ApprovedAt == nil || c.ApprovedAt.IsZero() {
			return errors.New("trusted capability requires approved_at")
		}
	}

	if c.TrustLevel != CapabilityTrustTrusted {
		if strings.TrimSpace(c.ApprovedBy) != "" {
			return errors.New("non-trusted capability must not set approved_by")
		}
		if c.ApprovedAt != nil && !c.ApprovedAt.IsZero() {
			return errors.New("non-trusted capability must not set approved_at")
		}
	}

	return nil
}
