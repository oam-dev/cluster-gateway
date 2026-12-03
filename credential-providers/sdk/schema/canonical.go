package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// Canonicalize re-encodes JSON with sorted object keys and no insignificant
// whitespace. Numbers keep their original text.
func Canonicalize(jsonBytes []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(jsonBytes))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after JSON value")
	}
	return json.Marshal(v)
}
