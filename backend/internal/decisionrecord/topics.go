package decisionrecord

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

const (
	// TopicsSchemaVersion is the supported ADR topic map format.
	TopicsSchemaVersion = "adr-topics-v1"
	// TopicsFileName names the optional map beside the declared index.
	TopicsFileName = "topics.json"
)

// TopicsPath returns the repository-relative path paired with indexPath.
func TopicsPath(indexPath string) string {
	return path.Join(path.Dir(indexPath), TopicsFileName)
}

// TopicMap is the repository's topic vocabulary and separate standing list.
type TopicMap struct {
	SchemaVersion string   `json:"schema_version"`
	Topics        []Topic  `json:"topics"`
	Standing      []string `json:"standing"`
}

// Topic associates path globs with decision record ids.
type Topic struct {
	Name    string   `json:"name"`
	Paths   []string `json:"paths"`
	Records []string `json:"records"`
}

// ErrInvalidTopics identifies a refused topic map.
var ErrInvalidTopics = errors.New("decisionrecord: invalid topic map")

// TopicsError locates a violation using the check-adr class and RFC 6901
// pointer. Key errors point to the containing object.
type TopicsError struct {
	Class   string
	Pointer string
	Detail  string
}

func (e *TopicsError) Error() string {
	// Keep even repository-controlled text on one bounded line.
	return fmt.Sprintf("[%s] at %q: %.160q", e.Class, e.Pointer, e.Detail)
}

// Unwrap lets callers recognize ErrInvalidTopics with errors.Is.
func (*TopicsError) Unwrap() error { return ErrInvalidTopics }

var (
	topicMapKeys     = []string{"schema_version", "topics", "standing"}
	topicKeys        = []string{"name", "paths", "records"}
	topicNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

func topicShape(ptr, detail string) error {
	return &TopicsError{Class: "C-topics-shape", Pointer: ptr, Detail: detail}
}

// ParseTopics reads one adr-topics-v1 document. Check shape as tokens arrive
// so the first malformed member wins even when fields are reordered. Only a
// complete, well-shaped map reaches glob validation. ValidateTopics checks
// references separately against the declared index.
func ParseTopics(raw []byte) (*TopicMap, error) {
	if !utf8.Valid(raw) {
		return nil, topicShape("", "invalid UTF-8")
	}
	d := topicDecoder{json.NewDecoder(bytes.NewReader(raw))}
	d.UseNumber()
	var tm TopicMap
	names := make(map[string]bool)
	err := d.object("", topicMapKeys, func(key string) error {
		var err error
		switch key {
		case "schema_version":
			tm.SchemaVersion, err = d.text("/schema_version")
			if err == nil && tm.SchemaVersion != TopicsSchemaVersion {
				return topicShape("/schema_version", "expected "+TopicsSchemaVersion)
			}
		case "topics":
			tm.Topics, err = topicArray(d, "/topics", func(ptr string) (Topic, error) {
				return d.topic(ptr, names)
			})
		case "standing":
			tm.Standing, err = d.ids("/standing")
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, topicShape("", "trailing data")
	}
	for i, topic := range tm.Topics {
		for j, glob := range topic.Paths {
			predicate := spec.Predicate{Paths: []string{glob}}
			if err := predicate.Validate(""); err != nil {
				return nil, &TopicsError{
					Class: "C-topics-glob", Pointer: fmt.Sprintf("/topics/%d/paths/%d", i, j),
					Detail: fmt.Sprintf("invalid path glob %.64q", glob),
				}
			}
		}
	}
	return &tm, nil
}

// Struct decoding folds keys and accepts duplicates. Instead consume only
// the next expected token, never descending into an unexpected container.
type topicDecoder struct{ *json.Decoder }

func (d topicDecoder) delim(ptr string, want json.Delim) error {
	tok, err := d.Token()
	if err != nil {
		return topicShape("", err.Error())
	}
	if tok != want {
		return topicShape(ptr, fmt.Sprintf("expected %q", want))
	}
	return nil
}

func (d topicDecoder) text(ptr string) (string, error) {
	tok, err := d.Token()
	if err != nil {
		return "", topicShape("", err.Error())
	}
	s, ok := tok.(string)
	if !ok {
		return "", topicShape(ptr, "expected string")
	}
	// encoding/json also substitutes RuneError for an unpaired surrogate.
	if strings.ContainsRune(s, utf8.RuneError) {
		return "", topicShape(ptr, "invalid Unicode in string")
	}
	return s, nil
}

func (d topicDecoder) object(ptr string, required []string, field func(string) error) error {
	if err := d.delim(ptr, '{'); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.text(ptr)
		if err != nil {
			return err
		}
		if !slices.Contains(required, key) {
			return topicShape(ptr, fmt.Sprintf("unknown key %.64q", key))
		}
		if seen[key] {
			return topicShape(ptr, "duplicate key "+key)
		}
		seen[key] = true
		if err := field(key); err != nil {
			return err
		}
	}
	if err := d.delim(ptr, '}'); err != nil {
		return err
	}
	for _, key := range required {
		if !seen[key] {
			return topicShape(ptr, "missing key "+key)
		}
	}
	return nil
}

func topicArray[T any](d topicDecoder, ptr string, read func(string) (T, error)) ([]T, error) {
	if err := d.delim(ptr, '['); err != nil {
		return nil, err
	}
	values := []T{}
	for d.More() {
		value, err := read(fmt.Sprintf("%s/%d", ptr, len(values)))
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, d.delim(ptr, ']')
}

func (d topicDecoder) topic(ptr string, names map[string]bool) (Topic, error) {
	var topic Topic
	err := d.object(ptr, topicKeys, func(key string) error {
		field := ptr + "/" + key
		switch key {
		case "name":
			name, err := d.text(field)
			if err != nil {
				return err
			}
			if !topicNamePattern.MatchString(name) {
				return topicShape(field, "invalid topic name")
			}
			if names[name] {
				return topicShape(field, "duplicate topic name")
			}
			names[name] = true
			topic.Name = name
		case "paths":
			paths, err := topicArray(d, field, d.text)
			if err != nil {
				return err
			}
			if len(paths) == 0 {
				return topicShape(field, "expected at least one path")
			}
			topic.Paths = paths
		case "records":
			var err error
			topic.Records, err = d.ids(field)
			return err
		}
		return nil
	})
	return topic, err
}

func (d topicDecoder) ids(ptr string) ([]string, error) {
	seen := make(map[string]bool)
	return topicArray(d, ptr, func(field string) (string, error) {
		id, err := d.text(field)
		if err != nil {
			return "", err
		}
		if !idPattern.MatchString(id) {
			return "", topicShape(field, "invalid record id")
		}
		if seen[id] {
			return "", topicShape(field, "duplicate record id")
		}
		seen[id] = true
		return id, nil
	})
}

// ValidateTopics checks references from a parsed map against its index.
// Repository coverage policy is separate (Uncovered).
func ValidateTopics(tm *TopicMap, idx *Index) error {
	known := make(map[string]bool, len(idx.Records))
	for _, r := range idx.Records {
		known[r.ID] = true
	}
	check := func(ptr string, ids []string) error {
		for i, id := range ids {
			if !known[id] {
				return &TopicsError{
					Class: "C-topics-ref", Pointer: fmt.Sprintf("%s/%d", ptr, i),
					Detail: fmt.Sprintf("unknown record %.64q", id),
				}
			}
		}
		return nil
	}
	for i, topic := range tm.Topics {
		if err := check(fmt.Sprintf("/topics/%d/records", i), topic.Records); err != nil {
			return err
		}
	}
	return check("/standing", tm.Standing)
}

// Uncovered returns ids in index order, starting at record number from,
// with neither applies_to nor a topic. Standing alone does not count.
func Uncovered(tm *TopicMap, idx *Index, from string) ([]string, error) {
	if !idPattern.MatchString(from) {
		return nil, fmt.Errorf("decisionrecord: invalid coverage cutoff %.64q", from)
	}
	listed := make(map[string]bool)
	for _, topic := range tm.Topics {
		for _, id := range topic.Records {
			listed[id] = true
		}
	}
	var ids []string
	for _, r := range idx.Records {
		if compareIDNumber(r.ID, from) >= 0 && len(r.AppliesTo) == 0 && !listed[r.ID] {
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}
