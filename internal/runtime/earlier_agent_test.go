package runtime

import "testing"

// WO-516@v1: an agent ID an earlier version stored, which the name rule refuses, is left out like an overlong one
func TestAnEarlierAgentIDOutsideTheRuleIsLeftOut(t *testing.T) {
	bus := newReplyBus(t, false)
	bus.register("reader-session", "agent/reader", []string{"x"})
	bus.exec("UPDATE agent_sessions SET agent_id = ?", "agent one")
	if value, _ := bus.read().Session["agent_id"].(string); value != "" {
		t.Errorf("the inbox carries the agent ID %q, which a renewal cannot send back", value)
	}
}
