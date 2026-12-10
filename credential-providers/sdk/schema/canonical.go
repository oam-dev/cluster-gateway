package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Canonicalize re-encodes JSON with sorted object keys and no insignificant
// whitespace. Numbers keep their original text. A duplicate object key is an error, so a
// repeated field cannot silently override an earlier one.
func Canonicalize(jsonBytes []byte) ([]byte, error) {
	if err := rejectDuplicateKeys(json.NewDecoder(bytes.NewReader(jsonBytes))); err != nil {
		return nil, err
	}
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

// rejectDuplicateKeys walks the first JSON value in dec and fails on a key repeated within one
// object. Syntax errors are left to the decode that follows.
func rejectDuplicateKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil
			}
			key, _ := keyTok.(string)
			if seen[key] {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = true
			if err := rejectDuplicateKeys(dec); err != nil {
				return err
			}
		}
		_, _ = dec.Token()
	case json.Delim('['):
		for dec.More() {
			if err := rejectDuplicateKeys(dec); err != nil {
				return err
			}
		}
		_, _ = dec.Token()
	}
	return nil
}
