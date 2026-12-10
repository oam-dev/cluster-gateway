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
	// Decode strictly first: the walk below runs only on valid JSON.
	dec := json.NewDecoder(bytes.NewReader(jsonBytes))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after JSON value")
	}
	if err := rejectDuplicateKeys(json.NewDecoder(bytes.NewReader(jsonBytes))); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// rejectDuplicateKeys walks the first JSON value in dec and fails on a key repeated within one
// object. Canonicalize calls it only on JSON that already decoded; a token error is still
// returned, because the decoder does not consume input on it and More would keep the walk going.
func rejectDuplicateKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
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
