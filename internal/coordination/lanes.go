package coordination

import "time"

type LaneWrite struct {
	InstanceIdentity string    `json:"instance_identity"`
	Issue            string    `json:"issue"`
	From             string    `json:"from"`
	To               string    `json:"to"`
	Reason           string    `json:"reason"`
	FenceToken       uint64    `json:"fence_token"`
	WrittenAt        time.Time `json:"written_at"`
}
