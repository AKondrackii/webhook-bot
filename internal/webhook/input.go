package webhook

import (
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"webhook-bot/internal/config"
)

func authenticate(a config.Auth, headers http.Header, raw []byte) bool {
	values := headers.Values(a.Header)
	if len(values) != 1 {
		return false
	}
	received := strings.TrimSpace(values[0])
	if a.Mode == "token" {
		actual, expected := sha256.Sum256([]byte(received)), sha256.Sum256([]byte(a.Secret))
		return subtle.ConstantTimeCompare(actual[:], expected[:]) == 1
	}
	var algorithm func() hash.Hash
	switch a.Algorithm {
	case "sha1":
		algorithm = sha1.New
	case "sha384":
		algorithm = sha512.New384
	case "sha512":
		algorithm = sha512.New
	default:
		algorithm = sha256.New
	}
	mac := hmac.New(algorithm, []byte(a.Secret))
	mac.Write(raw)
	digest := mac.Sum(nil)
	signature := hex.EncodeToString(digest)
	if a.Encoding == "base64" {
		signature = base64.StdEncoding.EncodeToString(digest)
	}
	return hmac.Equal([]byte(received), []byte(*a.Prefix+signature))
}

var errTooLarge = errors.New("payload too large")

func decompress(raw []byte, encoding string, limit int64) ([]byte, error) {
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return raw, nil
	}
	if !strings.EqualFold(encoding, "gzip") {
		return nil, errors.New("unsupported encoding")
	}
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if int64(len(data)) > limit {
		return nil, errTooLarge
	}
	return data, err
}

func decode(data []byte) (map[string]any, error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("invalid JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	// Reject duplicate keys, which could otherwise change the selected route
	// depending on the sender's JSON implementation.
	value, err := readValue(decoder, 0)
	object, ok := value.(map[string]any)
	if err != nil || !ok {
		return nil, errors.New("expected JSON object with unique keys")
	}
	return object, nil
}

func readValue(d *json.Decoder, depth int) (any, error) {
	if depth > 64 {
		return nil, errors.New("JSON nesting exceeds 64")
	}
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string) // json.Valid has already checked syntax.
			if _, exists := object[name]; exists {
				return nil, errors.New("duplicate JSON key")
			}
			value, err := readValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			object[name] = value
		}
		_, err = d.Token()
		return object, err
	case json.Delim('['):
		var array []any
		for d.More() {
			value, err := readValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		_, err = d.Token()
		return array, err
	default:
		return token, nil
	}
}

func extract(s config.Selector, headers http.Header, payload map[string]any) (string, error) {
	var value any
	if s.Header != "" {
		values := headers.Values(s.Header)
		if len(values) > 1 {
			return "", errors.New("ambiguous selector header")
		}
		if len(values) == 1 {
			value = values[0]
		}
	} else {
		value = payload
		for _, part := range strings.Split(s.JSONPath, ".") {
			if value == nil {
				return "", nil
			}
			obj, ok := value.(map[string]any)
			if !ok {
				return "", errors.New("selector path does not refer to an object")
			}
			value = obj[part]
		}
	}
	var result string
	switch v := value.(type) {
	case nil:
		return "", nil
	case string:
		result = v
	case json.Number:
		result = v.String()
	default:
		return "", errors.New("selector must refer to a string or number")
	}
	if len(result) > 256 || !utf8.ValidString(result) || strings.ContainsAny(result, "\r\n\x00") {
		return "", errors.New("invalid selector value")
	}
	return result, nil
}
