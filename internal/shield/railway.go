package shield

import (
	"context"
	"fmt"
)

// underAttackDurationSeconds is one hour, matching Railway's "1h" preset for
// Under Attack Mode.
const underAttackDurationSeconds = 3600

// EnableUnderAttack switches Railway's Under Attack Mode on for one hour via
// Railway's GraphQL API.
func (e *RailwayEdge) EnableUnderAttack(ctx context.Context) error {
	err := e.call(ctx, `mutation SetServiceUnderAttackMode($input: SetServiceUnderAttackModeInput!) {
		setServiceUnderAttackMode(input: $input) { id enabled underAttackModeUntil } }`,
		map[string]any{"input": map[string]any{
			"serviceId":       e.serviceID,
			"environmentId":   e.environmentID,
			"enabled":         true,
			"durationSeconds": underAttackDurationSeconds,
		}}, nil)
	if err != nil {
		return fmt.Errorf("enable under attack mode: %w", err)
	}
	return nil
}

// RailwayEnabler returns an Enabler that switches Railway's Under Attack Mode
// on for one hour via Railway's GraphQL API, authenticated with a project token.
func RailwayEnabler(token, serviceID, environmentID string) Enabler {
	return NewRailwayEdge(token, serviceID, environmentID).EnableUnderAttack
}
