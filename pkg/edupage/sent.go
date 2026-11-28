package edupage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrUnsure: a send went out but EduPage's answer was lost (the connection broke after the request, or
	// a gateway answered for EduPage). EduPage may have the message or not, so it must not be sent again.
	ErrUnsure = errors.New("the message went out, but edupage's answer was lost")
	// ErrRefused: EduPage answered that it did not take the message.
	ErrRefused = errors.New("edupage did not accept the message")
)

// Check tells a send which of the signed-in person's items are new: Known reports the ids the bridge
// already has, Since (EduPage's local "2006-01-02 15:04:05") is when the send began, a minute early.
type Check struct {
	Known func(int64) bool
	Since string
}

func (k Check) known(id int64) bool { return k.Known != nil && k.Known(id) }

// SinceNow is a Check's Since for a send that begins now, with a minute's leeway for the clocks.
func SinceNow() string { return time.Now().Add(-time.Minute).In(Location).Format(time.DateTime) }

// postSend is postForm for createItem and createReply: an error once the request may have reached EduPage
// is ErrUnsure, never a failure the user would answer by sending again.
func (c *Client) postSend(ctx context.Context, addr, form string) ([]byte, error) {
	resp, data, err := c.postForm(ctx, addr, form)
	if err == nil {
		return data, nil
	}
	var dns *net.DNSError
	var op *net.OpError
	if resp == nil && (errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial") {
		return nil, err // it never reached EduPage
	}
	return nil, fmt.Errorf("%w: %v", ErrUnsure, err)
}

// SameText compares two message texts by their words: EduPage keeps a text HTML-escaped and with its own
// line breaks.
func SameText(a, b string) bool {
	norm := func(s string) string { return strings.Join(strings.Fields(html.UnescapeString(s)), " ") }
	return norm(a) == norm(b)
}

// ownItem is the newest of the signed-in person's items with this text, as a reply in root (or a new
// message when root is 0), that the bridge has never seen, nor removed, nor added before since.
func ownItem(items []Item, userID, text string, root int64, chk Check) int64 {
	var found int64
	for i := range items {
		it := &items[i]
		id, err := strconv.ParseInt(string(it.ID), 10, 64)
		if err != nil || chk.known(id) || !it.IsMine(userID) || (it.Helper != "" && it.Helper != "0") || it.IsRemoved() ||
			!SameText(string(it.Text), text) || (chk.Since != "" && string(it.Added) < chk.Since) || it.ReplyTo.Int() != root {
			continue
		}
		found = max(found, id)
	}
	return found
}

// sentID is the id of what createItem or createReply just made. EduPage names it in "changes" only
// sometimes (also edupage-api issue 62); a reply often comes back as the thread's replies ("reakcie"), and
// otherwise the message tab is read again. 0 with no error: EduPage said ok but hid the id, so a later read
// finds it. ErrRefused when EduPage said no, ErrUnsure when it said nothing and nothing new is there yet.
func (c *Client) sentID(ctx context.Context, data []byte, text string, root int64, chk Check) (int64, error) {
	decoded, err := DecodeResponse(string(data))
	if err != nil {
		return 0, ErrSessionExpired
	}
	var answer struct {
		Status  any              `json:"status"`
		Changes []map[string]any `json:"changes"`
		Reakcie []Item           `json:"reakcie"`
		Data    struct {
			Reakcie []Item `json:"reakcie"`
		} `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(decoded))
	dec.UseNumber()
	if dec.Decode(&answer) != nil {
		var other any
		if json.Unmarshal(decoded, &other) == nil {
			return 0, ErrRefused // an answer, but not about a message
		}
		return 0, ErrSessionExpired // the login page
	}
	status := strings.ToLower(strings.TrimSpace(fmt.Sprint(answer.Status)))
	if answer.Status == nil {
		status = ""
	}
	if status != "" && status != "ok" {
		return 0, ErrRefused
	}
	str := func(m map[string]any, k string) (string, bool) {
		v, ok := m[k]
		if !ok || v == nil {
			return "", ok
		}
		return fmt.Sprint(v), true
	}
	me := c.UserID()
	for _, ch := range answer.Changes {
		raw, _ := str(ch, "timelineid")
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || chk.known(id) {
			continue
		}
		owner, _ := str(ch, "vlastnik")
		if owner != "" && strings.ReplaceAll(owner, "Only", "") != me {
			continue
		}
		if t, ok := str(ch, "text"); ok && !SameText(t, text) {
			continue
		}
		if r, ok := str(ch, "reakcia_na"); ok && Str(r).Int() != root {
			continue
		}
		if at, ok := str(ch, "cas_pridania"); ok && chk.Since != "" && at < chk.Since {
			continue
		}
		return id, nil
	}
	var found int64
	if root != 0 {
		replies := append(answer.Reakcie, answer.Data.Reakcie...)
		for i := range replies {
			if replies[i].ReplyTo == "" {
				replies[i].ReplyTo = Str(strconv.FormatInt(root, 10))
			}
		}
		found = ownItem(replies, me, text, root, chk)
	}
	if found == 0 && me != "" {
		if tl, err := c.Timeline(ctx, time.Now().AddDate(0, 0, -1), "messages"); err == nil {
			found = ownItem(tl.Items, me, text, root, chk)
		}
	}
	switch {
	case found != 0:
		return found, nil
	case status == "ok":
		return 0, nil
	default:
		return 0, ErrUnsure // neither yes nor no, and the tab may show it only later
	}
}
