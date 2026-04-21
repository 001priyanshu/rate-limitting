package api

import "encoding/json"

// SubmitRequest is the POST /request body.
type SubmitRequest struct {
	UserID  string          `json:"user_id"`
	Payload json.RawMessage `json:"payload"`
}

// SubmitResponse confirms acceptance (async — actual DB write may lag).
type SubmitResponse struct {
	Status string `json:"status"`
}

// ErrorResponse is a uniform error envelope.
type ErrorResponse struct {
	Error string `json:"error"`
}
