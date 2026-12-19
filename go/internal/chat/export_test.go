package chat

import (
	"encoding/json"

	"github.com/GottZ/ctx/internal/llm"
)

// RenderArchivedMessagesForTest renders the messages of a web chat call from
// the inputs its call archive row keeps (renderMessages).
func RenderArchivedMessagesForTest(inputs []byte) ([]llm.ChatMsg, error) {
	var in chatInputs
	if err := json.Unmarshal(inputs, &in); err != nil {
		return nil, err
	}
	return renderMessages(in), nil
}
