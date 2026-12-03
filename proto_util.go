package main

// SMALL SHARED HELPERS THE PROTOCOL'S OPS USE. They live in their own file so both the Windows
// transport and any future one read the same code.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

// jsonUnmarshalBody decodes a request body, treating an absent body as "no fields set" rather than
// an error - so `{"op":"ping"}` needs no `body` at all.
func jsonUnmarshalBody(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("the body is not the shape this op expects: %w", err)
	}
	return nil
}

// b64 / unb64 carry raw bytes through a JSON string. File contents and command output are both
// arbitrary bytes on Windows (UTF-16 console output is the common case), so neither is ever assumed
// to be UTF-8.
func b64(b []byte) string          { return base64.StdEncoding.EncodeToString(b) }
func unb64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }