package protocol

// Message is a v1 control channel JSON message.
type Message struct {
	Type          string `json:"type"`
	Version       int    `json:"version,omitempty"`
	URL           string `json:"url,omitempty"`
	SessionSecret string `json:"session_secret,omitempty"`
	RequestID     string `json:"request_id,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Code          string `json:"code,omitempty"`
}
