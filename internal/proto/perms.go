package proto

// Permission model: a bitmask per role, checked per channel with an
// optional per-channel override. Simple, auditable, and enough to keep
// a user out of a private channel.

type PermBit uint32

const (
	PermJoinChannel  PermBit = 1 << iota // enter the channel
	PermSpeak                            // transmit audio
	PermChat                             // send channel chat
	PermKick                             // remove a user
	PermEditChannels                     // create/rename/delete
	PermGrant                            // change roles
)

const PermAll = PermJoinChannel | PermSpeak | PermChat | PermKick | PermEditChannels | PermGrant

// PermBits is a set of PermBit, serialized as a number.
type PermBits uint32

func (p PermBits) Has(b PermBit) bool { return uint32(p)&uint32(b) != 0 }

// Role defaults. A channel may override with its own Permissions field.
var RolePerms = map[string]PermBits{
	"admin":      PermBits(PermAll),
	"moderator":  PermBits(PermJoinChannel | PermSpeak | PermChat | PermKick),
	"guest":      PermBits(PermJoinChannel | PermSpeak | PermChat),
	"listener":   PermBits(PermJoinChannel | PermChat), // can hear/text, cannot transmit
	"restricted": 0,
}
