package config

import "fmt"

// The values of Config.FollowUp.
const (
	FollowUpSteer = "steer"
	FollowUpQueue = "queue"
)

// ParseFollowUp returns the follow-up behavior s names, FollowUpSteer for "".
func ParseFollowUp(s string) (string, error) {
	switch s {
	case "", FollowUpSteer:
		return FollowUpSteer, nil
	case FollowUpQueue:
		return FollowUpQueue, nil
	}
	return "", fmt.Errorf("follow_up: %q is not %q or %q", s, FollowUpSteer, FollowUpQueue)
}
