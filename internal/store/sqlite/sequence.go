package sqlite

// SequenceName identifies one SQLite allocator sequence.
type SequenceName string

const (
	SequenceMessageFanout SequenceName = "message_fanout_seq"
	SequenceSecretChatID  SequenceName = "secret_chats_id_seq"
)

// String returns the database key for a known allocator sequence.
func (name SequenceName) String() string {
	switch name {
	case SequenceMessageFanout, SequenceSecretChatID:
		return string(name)
	default:
		return ""
	}
}
