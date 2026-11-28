package connector

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

// ErrNoRecipient: outside a person's room or a new message's room EduPage needs a message to answer.
var ErrNoRecipient = bridgev2.WrapErrorInStatus(errors.New("EduPage needs a recipient: reply to a message, or write in a person's chat")).
	WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).
	WithStatus(event.MessageStatusFail).WithErrorReason(event.MessageStatusUnsupported)

type upload struct {
	name, mimeType string
	data           []byte
}

// outgoing is a message on its way to EduPage: a reply in thread root to recipient, or a new message whose
// recipients and choices to gives, checked with the session that sends it.
type outgoing struct {
	root      int64
	recipient string
	to        func(c *edupage.Client) (string, *edupage.Options, error)
	text      string
	files     []upload
}

func (ec *EduPageClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	// A homeserver may deliver an event again: one that is on its way or saved is not sent twice.
	if ec.isPending(ctx, msg.Event.ID) {
		return &bridgev2.MatrixMessageResponse{Pending: true}, nil
	}
	if saved, err := ec.Main.Bridge.DB.Message.GetPartByMXID(ctx, msg.Event.ID); err == nil && saved != nil {
		return &bridgev2.MatrixMessageResponse{Pending: true}, nil
	}
	if ec.Main.weft() && msg.Portal.ID == schoolPortal {
		return ec.weftMessage(ctx, msg)
	}
	content := msg.Content
	text := content.Body
	var files []upload
	switch content.MsgType {
	case event.MsgText, event.MsgNotice:
	case event.MsgEmote:
		text = "* " + text
	case event.MsgImage, event.MsgFile, event.MsgVideo, event.MsgAudio:
		f, err := ec.download(ctx, content)
		if err != nil {
			return nil, err
		}
		files = append(files, *f)
		text = ""
		if content.FileName != "" && content.Body != content.FileName {
			text = content.Body
		}
	default:
		return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
	}
	o := &outgoing{text: text, files: files}
	if msg.ReplyTo != nil {
		meta, _ := msg.ReplyTo.Metadata.(*MessageMetadata)
		if meta == nil || meta.Sig != "" {
			return nil, ErrNoRecipient // a notice is no thread to answer in
		}
		var err error
		if o.root, o.recipient, err = ec.replyTarget(ctx, msg.ReplyTo, false); err != nil {
			return nil, refused(err)
		}
	} else if person, isPerson := portalPerson(msg.Portal.ID); isPerson {
		to := sendID(person)
		o.to = func(*edupage.Client) (string, *edupage.Options, error) { return to, nil, nil }
	} else if komu, isKomu := portalKomu(msg.Portal.ID); isKomu {
		o.to = func(c *edupage.Client) (string, *edupage.Options, error) {
			to, err := komuTo(c, komu)
			if err != nil {
				return "", nil, err
			}
			// Only a teacher's new message has the choices; everyone else's ignores them.
			if c.Role() != edupage.RoleTeacher {
				return to, nil, nil
			}
			opts, err := messageOptions(msg.Event)
			return to, opts, err
		}
	} else {
		return nil, ErrNoRecipient
	}
	return ec.send(ctx, msg, o)
}

// replyTarget is the thread a reply answers and whom it goes to (edupage.ReplyRecipient): the author alone
// unless toAll, where the thread went to several. The thread's first message is read as EduPage gave it,
// else from what the bridge kept with it; one known only as the user's own goes to whom they wrote to.
func (ec *EduPageClient) replyTarget(ctx context.Context, replied *database.Message, toAll bool) (int64, string, error) {
	meta := replied.Metadata.(*MessageMetadata)
	root := meta.Root
	if root == 0 {
		root = parseMessageID(replied.ID)
	}
	if raw := ec.rawItem(ctx, root); raw != nil {
		recipient, err := edupage.ReplyRecipient(edupage.ReplyAudience(raw, ec.userID()), string(raw.Owner), toAll)
		return root, recipient, err
	}
	first := replied
	if parseMessageID(replied.ID) != root {
		var err error
		if first, err = ec.Main.Bridge.DB.Message.GetFirstPartByID(ctx, ec.UserLogin.ID, makeMessageID(root)); err != nil {
			return 0, "", err
		}
	}
	if first == nil {
		return 0, "", fmt.Errorf("thread %d is unknown", root)
	}
	fm := first.Metadata.(*MessageMetadata)
	switch {
	case fm.Own || first.SenderID == ec.ownID():
		return root, "", nil
	case fm.Owner != "":
		recipient, err := edupage.ReplyRecipient(fm.Audience, fm.Owner, toAll)
		return root, recipient, err
	}
	return 0, "", fmt.Errorf("thread %d keeps no first message to tell whom a reply goes to", root)
}

// sendError: a send that surely did not go, with what the user reads (Weft's mode says it itself).
type sendError struct {
	err  error
	text string
}

func (e sendError) Error() string { return e.err.Error() }
func (e sendError) Unwrap() error { return e.err }

// send sends o for msg, written down first (pending.go); every way out but a sure failure is Pending: the
// bridge saves the message and gives its ✓ itself.
func (ec *EduPageClient) send(ctx context.Context, msg *bridgev2.MatrixMessage, o *outgoing) (*bridgev2.MatrixMessageResponse, error) {
	p := &pendingSend{EventID: msg.Event.ID, Sender: msg.Event.Sender, Portal: msg.Portal.ID, Room: msg.Portal.MXID,
		Root: o.root, Text: o.text, Since: edupage.SinceNow(), At: time.Now()}
	known := func(n int64) bool {
		if ec.rawItem(ctx, n) != nil {
			return true
		}
		m, err := ec.Main.Bridge.DB.Message.GetFirstPartByID(ctx, ec.UserLogin.ID, makeMessageID(n))
		return err != nil || m != nil
	}
	var msgID int64
	written := false
	err := ec.withSession(ctx, func(c *edupage.Client) (err error) {
		var to string
		var opts *edupage.Options
		if o.to != nil {
			if to, opts, err = o.to(c); err != nil {
				return err // before any file goes up
			}
		}
		if !written {
			if err = ec.addPending(ctx, p); err != nil {
				return err
			}
			written = true
		}
		// Uploaded with the session that sends, so a renewed session uploads them again.
		atts := map[string]string{}
		for _, f := range o.files {
			path, name, err := c.Upload(ctx, f.name, f.mimeType, f.data)
			if err != nil {
				return err
			}
			atts[path] = name
		}
		chk := edupage.Check{Known: known, Since: p.Since}
		if o.to == nil {
			msgID, err = c.SendReply(ctx, o.root, o.recipient, o.text, atts, chk)
		} else {
			msgID, err = c.SendMessage(ctx, to, o.text, atts, opts, chk)
		}
		return err
	})
	switch {
	case errors.Is(err, edupage.ErrUnsure):
		// The row stays: a poll that finds it gives the ✓, else the user hears after unsureAfter that it did not go.
		ec.UserLogin.Log.Warn().Err(err).Stringer("event_id", msg.Event.ID).Msg("EduPage's answer to a send was lost")
		return &bridgev2.MatrixMessageResponse{Pending: true}, nil
	case err != nil:
		if written {
			if dropErr := ec.dropPending(ctx, p.EventID); dropErr != nil {
				ec.UserLogin.Log.Warn().Err(dropErr).Msg("Failed to forget a send that did not go")
			}
		}
		return nil, err
	case msgID == 0:
		// EduPage took it without saying which it is: the ✓ now, the id from a later poll.
		p.Acked = true
		if err = ec.addPending(ctx, p); err != nil {
			ec.UserLogin.Log.Warn().Err(err).Msg("Failed to note a sent message")
		}
		ec.sentStatus(ctx, p, 0)
		return &bridgev2.MatrixMessageResponse{Pending: true}, nil
	}
	if err = ec.linkSent(ctx, p, msgID, o.root, time.Now()); err != nil {
		// EduPage has it: the row stays for a poll to link, nothing may say it did not go.
		ec.UserLogin.Log.Warn().Err(err).Msg("Failed to save a sent message")
	}
	return &bridgev2.MatrixMessageResponse{Pending: true}, nil
}

var reReplyQuote = regexp.MustCompile(`^(> .*\n)+\n`)

// Weft's notices about a message that did not go, as its Python bridge said them.
const (
	weftNoRecipient  = "Neodoslané: EduPage nevie poslať správu bez adresáta. Odpovedz na konkrétnu správu."
	weftNotConnected = "Neodoslané: EduPage nie je pripojený."
	weftNotOffered   = "Neodoslané: niektorého adresáta EduPage teraz neponúka. Vyber adresátov v Ctrl+N znova."
)

// weftMessage is a message Weft wrote in the EduPage room: a reply in a thread, or a new message to the
// ghost in sk.karchi.edupage.recipient or the ids in sk.karchi.edupage.recipients, with files listed in
// sk.karchi.edupage.files. What did not go the bot says as a reply.
func (ec *EduPageClient) weftMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	raw := msg.Event.Content.Raw
	if _, bridged := raw[keyMark]; bridged || msg.Content.MsgType != event.MsgText {
		return &bridgev2.MatrixMessageResponse{Pending: true}, nil // only Weft's own messages go to EduPage
	}
	var fileList []map[string]any
	if list, ok := raw[keyFiles].([]any); ok {
		for _, f := range list {
			if m, ok := f.(map[string]any); ok {
				fileList = append(fileList, m)
			}
		}
	}
	text := strings.TrimSpace(reReplyQuote.ReplaceAllString(msg.Content.Body, ""))
	if text == "" && len(fileList) == 0 {
		return &bridgev2.MatrixMessageResponse{Pending: true}, nil
	}
	o := &outgoing{text: text}
	fail := func(err error, text string) (*bridgev2.MatrixMessageResponse, error) {
		return nil, ec.weftRefuse(ctx, msg, sendError{err: err, text: text})
	}
	answers := msg.Content.RelatesTo.GetReplyTo()
	var ids []string
	if list, ok := raw[keyRecipients].([]any); ok {
		for _, x := range list {
			s, isStr := x.(string)
			if !isStr {
				ids = nil
				break
			}
			ids = append(ids, s)
		}
		if len(ids) > 200 {
			ids = ids[:200]
		}
	}
	ghost, _ := raw[keyRecipient].(string)
	switch {
	case answers != "":
		replied := msg.ReplyTo
		if replied == nil || replied.Metadata.(*MessageMetadata).Sig != "" {
			return fail(errors.New("a reply to no thread"), weftNoRecipient)
		}
		toAll, _ := raw[keyReplyTo].(string)
		var err error
		if o.root, o.recipient, err = ec.replyTarget(ctx, replied, toAll == "all"); err != nil {
			return fail(err, ec.notSent())
		}
	case len(ids) > 0:
		o.to = func(c *edupage.Client) (string, *edupage.Options, error) {
			_, edu, err := pick(c.Recipients(), ids, true)
			if err != nil {
				return "", nil, sendError{err: err, text: weftNotOffered}
			}
			var opts *edupage.Options
			if c.Role() == edupage.RoleTeacher {
				opts = weftOptions(raw[keyOptions])
			}
			return strings.Join(edu, ";"), opts, nil
		}
	default:
		person, ok := ec.Main.Bridge.Matrix.ParseGhostMXID(id.UserID(ghost))
		to := sendID(person)
		if !ok || to == "" || !ec.knownPerson(ctx, person) {
			return fail(errors.New("no recipient"), weftNoRecipient)
		}
		o.to = func(*edupage.Client) (string, *edupage.Options, error) { return to, nil, nil }
	}
	for _, f := range fileList {
		up, err := ec.weftFile(ctx, f)
		if err != nil {
			return fail(err, fmt.Sprintf("Táto správa neodišla do EduPage: %s. Skús iný súbor alebo ju pošli bez neho.", err))
		}
		o.files = append(o.files, *up)
	}
	resp, err := ec.send(ctx, msg, o)
	if err == nil {
		return resp, nil
	}
	var known sendError
	switch {
	case errors.As(err, &known):
		return nil, ec.weftRefuse(ctx, msg, known)
	case errors.Is(err, edupage.ErrFileRefused):
		name := strings.TrimSpace(strings.TrimPrefix(err.Error(), edupage.ErrFileRefused.Error()))
		return fail(err, fmt.Sprintf("Táto správa neodišla do EduPage: EduPage neprijal prílohu %s. Skús iný súbor alebo ju pošli bez neho.", name))
	case errors.Is(err, ErrNeedsLogin):
		return fail(err, weftNotConnected)
	}
	return fail(err, ec.notSent())
}

// weftRefuse says why a message did not go, as the bot's reply in Weft's words, and fails its status
// without bridgev2's own notice.
func (ec *EduPageClient) weftRefuse(ctx context.Context, msg *bridgev2.MatrixMessage, e sendError) error {
	if _, err := ec.say(ctx, msg.Portal.MXID, msg.Event.ID, e.text, unsureTxn(msg.Event.ID)); err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("Failed to say that a message did not go")
	}
	return bridgev2.WrapErrorInStatus(e.err).WithIsCertain(true).WithSendNotice(false).
		WithStatus(event.MessageStatusFail).WithErrorReason(event.MessageStatusGenericError)
}

// knownPerson: someone the user may start a message to by their ghost, a teacher of the school or someone
// whose messages the bridge has.
func (ec *EduPageClient) knownPerson(ctx context.Context, person networkid.UserID) bool {
	if _, ok := ec.teachers.Load(person); ok {
		return true
	}
	ghost, err := ec.Main.Bridge.DB.Ghost.GetByID(ctx, person)
	return err == nil && ghost != nil
}

// weftOptions reads a teacher's choices as Weft gives them; anything else is EduPage's default.
func weftOptions(v any) *edupage.Options {
	m, _ := v.(map[string]any)
	important, _ := m["important"].(bool)
	replies, _ := m["replies"].(string)
	if replies != "author" && replies != "none" {
		replies = "all"
	}
	return &edupage.Options{Important: important, Replies: replies}
}

var reMXC = regexp.MustCompile(`^mxc://[^/]+/[A-Za-z0-9_-]+$`)

// weftFile is one file of sk.karchi.edupage.files, from the homeserver's media store.
func (ec *EduPageClient) weftFile(ctx context.Context, f map[string]any) (*upload, error) {
	uri, _ := f["url"].(string)
	if !reMXC.MatchString(uri) {
		return nil, errors.New("príloha nemá platnú adresu")
	}
	name, _ := f["name"].(string)
	if name == "" {
		name = "subor"
	}
	kind, _ := f["mimetype"].(string)
	data, err := ec.Main.Bridge.Bot.DownloadMedia(ctx, id.ContentURIString(uri), nil)
	if err != nil {
		return nil, fmt.Errorf("prílohu %s sa nepodarilo načítať", name)
	}
	if int64(len(data)) > ec.Main.Config.MaxFileSize {
		return nil, fmt.Errorf("príloha je väčšia ako %d MB", ec.Main.Config.MaxFileSize>>20)
	}
	return &upload{name: name, mimeType: kind, data: data}, nil
}

func (ec *EduPageClient) download(ctx context.Context, content *event.MessageEventContent) (*upload, error) {
	name := content.FileName
	if name == "" {
		name = content.Body
	}
	if name == "" {
		name = "subor"
	}
	kind := "application/octet-stream"
	if content.Info != nil && content.Info.MimeType != "" {
		kind = content.Info.MimeType
	}
	uri := content.URL
	if content.File != nil {
		uri = content.File.URL
	}
	data, err := ec.Main.Bridge.Bot.DownloadMedia(ctx, uri, content.File)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
	}
	if int64(len(data)) > ec.Main.Config.MaxFileSize {
		return nil, fmt.Errorf("%w: the file is larger than %d MB", bridgev2.ErrMediaTooLarge, ec.Main.Config.MaxFileSize>>20)
	}
	return &upload{name: name, mimeType: kind, data: data}, nil
}
