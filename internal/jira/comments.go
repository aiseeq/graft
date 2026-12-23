package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// timeLayout is how Jira writes the time of a comment or a history entry.
const timeLayout = "2006-01-02T15:04:05.000-0700"

// Comment is one comment of an item.
type Comment struct {
	AuthorID string
	Created  time.Time
	// Text is the body with its formatting dropped: the text of each block
	// on a line of its own.
	Text string
}

// commentPage is how many comments one request reads.
const commentPage = 100

// Comments reads every comment of an item, oldest first.
func (c *Client) Comments(ctx context.Context, key string) ([]Comment, error) {
	var all []Comment
	for start := 0; ; {
		data, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/rest/api/3/issue/%s/comment?startAt=%d&maxResults=%d&orderBy=created", key, start, commentPage), nil, http.StatusOK)
		if err != nil {
			return nil, err
		}
		var page struct {
			Total    int `json:"total"`
			Comments []struct {
				Author struct {
					AccountID string `json:"accountId"`
				} `json:"author"`
				Created string          `json:"created"`
				Body    json.RawMessage `json:"body"`
			} `json:"comments"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("%s: unexpected comments JSON: %w", key, err)
		}
		for _, raw := range page.Comments {
			created, err := time.Parse(timeLayout, raw.Created)
			if err != nil {
				return nil, fmt.Errorf("%s: a comment created at %q: %w", key, raw.Created, err)
			}
			var body adfNode
			if err := json.Unmarshal(raw.Body, &body); err != nil {
				return nil, fmt.Errorf("%s: unexpected comment body: %w", key, err)
			}
			var text strings.Builder
			body.write(&text)
			all = append(all, Comment{AuthorID: raw.Author.AccountID, Created: created, Text: strings.TrimSpace(text.String())})
		}
		start += len(page.Comments)
		if start >= page.Total {
			return all, nil
		}
		if len(page.Comments) == 0 {
			return nil, fmt.Errorf("%s: comments page at %d is empty but %d remain", key, start, page.Total-start)
		}
	}
}

// adfNode is a node of the Atlassian document format a comment body is in.
type adfNode struct {
	Type    string    `json:"type"`
	Text    string    `json:"text"`
	Content []adfNode `json:"content"`
}

// write appends the text of the node: a block of text, a paragraph or a
// heading, ends with a line break, and inline nodes run on.
func (n *adfNode) write(b *strings.Builder) {
	switch n.Type {
	case "text":
		b.WriteString(n.Text)
	case "hardBreak":
		b.WriteString("\n")
	}
	for i := range n.Content {
		n.Content[i].write(b)
	}
	switch n.Type {
	case "paragraph", "heading", "codeBlock":
		b.WriteString("\n")
	}
}

// descriptionText extracts plain text from Jira's string or ADF description.
func descriptionText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 {
		return "", nil
	}
	if string(raw) == "null" {
		return "", nil
	}
	var plain string
	if raw[0] == '"' {
		if err := json.Unmarshal(raw, &plain); err != nil {
			return "", fmt.Errorf("invalid string description: %w", err)
		}
		return plain, nil
	}
	var body adfNode
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", fmt.Errorf("invalid ADF description: %w", err)
	}
	if body.Type != "doc" {
		return "", fmt.Errorf("invalid ADF description: expected document, got %q", body.Type)
	}
	var text strings.Builder
	body.write(&text)
	return strings.TrimSpace(text.String()), nil
}

// DescriptionWord returns the first complete text word that starts with root.
func DescriptionWord(text, root string) (string, bool) {
	want := strings.ToLower(root)
	for start := 0; start < len(text); {
		_, size := utf8.DecodeRuneInString(text[start:])
		if size == 0 {
			break
		}
		r, _ := utf8.DecodeRuneInString(text[start:])
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			start += size
			continue
		}
		end := start + size
		for end < len(text) {
			r, size = utf8.DecodeRuneInString(text[end:])
			if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
				break
			}
			end += size
		}
		word := text[start:end]
		if strings.HasPrefix(strings.ToLower(word), want) {
			return word, true
		}
		start = end
	}
	return "", false
}

// CameInto returns when the item last came into one of the statuses from a
// status outside them: when its work began, for the statuses of work. It is
// zero when the history shows no such move, for an item created in one of
// them, say.
func (c *Client) CameInto(ctx context.Context, key string, statuses []string) (time.Time, error) {
	var last time.Time
	err := c.changelog(ctx, key, func(value json.RawMessage) (bool, error) {
		var entry struct {
			Created string `json:"created"`
			Items   []struct {
				FieldID    string `json:"fieldId"`
				FromString string `json:"fromString"`
				ToString   string `json:"toString"`
			} `json:"items"`
		}
		if err := json.Unmarshal(value, &entry); err != nil {
			return false, fmt.Errorf("%s: unexpected changelog entry: %w", key, err)
		}
		for _, item := range entry.Items {
			if item.FieldID != "status" || !slices.Contains(statuses, item.ToString) || slices.Contains(statuses, item.FromString) {
				continue
			}
			when, err := time.Parse(timeLayout, entry.Created)
			if err != nil {
				return false, fmt.Errorf("%s: a history entry created at %q: %w", key, entry.Created, err)
			}
			if when.After(last) {
				last = when
			}
		}
		return false, nil
	})
	return last, err
}
