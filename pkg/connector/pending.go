package connector

// A message from Matrix is written down before it goes to EduPage, so that whatever happens on the way it
// is never sent twice nor said to have gone when it did not: EduPage's answer names it (saved at once),
// EduPage says ok without its id (it gets its ✓, a poll finds its id), or the answer is lost (a poll that
// finds it gives the ✓; after unsureAfter the user is told it did not go, and that notice is taken back if
// EduPage shows it later after all). A row is kept a day: a poll reads a week, so a send not seen by then
// never will be.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

const (
	unsureAfter = 10 * time.Minute
	pendingDays = 24 * time.Hour
)

// pendingSend is one row of edupage_pending. Root is the thread a reply answers, 0 for a new message.
// Acked: the user already has the ✓ (EduPage said ok without the id). Notice: the "did not go" said for
// it, "?" while it is being said (its event id comes from sending its transaction again).
type pendingSend struct {
	EventID id.EventID
	Sender  id.UserID
	Portal  networkid.PortalID
	Room    id.RoomID
	Root    int64
	Text    string
	Since   string
	At      time.Time
	Acked   bool
	Notice  string
}

func (ec *EduPageClient) addPending(ctx context.Context, p *pendingSend) error {
	_, err := ec.Main.Bridge.DB.Exec(ctx, `INSERT INTO edupage_pending (event_id, login, portal, room, root, text, since, at, acked, notice)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (event_id) DO UPDATE SET acked=excluded.acked`,
		string(p.EventID), ec.login(), string(p.Portal), string(p.Room), p.Root, p.Text, p.Since, p.At.Unix(), p.Acked, p.Notice)
	return err
}

func (ec *EduPageClient) dropPending(ctx context.Context, evt id.EventID) error {
	_, err := ec.Main.Bridge.DB.Exec(ctx, `DELETE FROM edupage_pending WHERE event_id=$1`, string(evt))
	return err
}

func (ec *EduPageClient) setNotice(ctx context.Context, evt id.EventID, notice string) error {
	_, err := ec.Main.Bridge.DB.Exec(ctx, `UPDATE edupage_pending SET notice=$2 WHERE event_id=$1`, string(evt), notice)
	return err
}

// isPending: a send of this event is on its way or waits for a poll (a homeserver that delivers an event again).
func (ec *EduPageClient) isPending(ctx context.Context, evt id.EventID) bool {
	var one int
	return ec.Main.Bridge.DB.QueryRow(ctx, `SELECT 1 FROM edupage_pending WHERE event_id=$1`, string(evt)).Scan(&one) == nil
}

// pendingRows are this login's rows, newest first; rows older than a day go.
func (ec *EduPageClient) pendingRows(ctx context.Context) ([]*pendingSend, error) {
	if _, err := ec.Main.Bridge.DB.Exec(ctx, `DELETE FROM edupage_pending WHERE login=$1 AND at<$2`, ec.login(),
		time.Now().Add(-pendingDays).Unix()); err != nil {
		return nil, err
	}
	rows, err := ec.Main.Bridge.DB.Query(ctx, `SELECT event_id, portal, room, root, text, since, at, acked, notice
		FROM edupage_pending WHERE login=$1 ORDER BY at DESC, since DESC`, ec.login())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pendingSend
	for rows.Next() {
		var p pendingSend
		var at int64
		if err = rows.Scan(&p.EventID, &p.Portal, &p.Room, &p.Root, &p.Text, &p.Since, &at, &p.Acked, &p.Notice); err != nil {
			return nil, err
		}
		p.At = time.Unix(at, 0)
		out = append(out, &p)
	}
	return out, rows.Err()
}

// matchPending is the newest send this own item is: the same thread (root 0 for a new message), the same
// words, added after the send began. A text sent again after its "did not go" is the one EduPage now shows.
func (ec *EduPageClient) matchPending(ctx context.Context, it *edupage.Item, root int64) *pendingSend {
	rows, err := ec.pendingRows(ctx)
	if err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("Failed to read the sends on their way")
		return nil
	}
	for _, p := range rows {
		if p.Root == root && edupage.SameText(p.Text, string(it.Text)) && string(it.Added) >= p.Since {
			return p
		}
	}
	return nil
}

// linkSent records that EduPage has the send as item id in thread root: the message is saved under that
// id (a poll then never posts it again), the user gets the ✓, and a "did not go" said too early is taken back.
func (ec *EduPageClient) linkSent(ctx context.Context, p *pendingSend, msgID, root int64, at time.Time) error {
	ec.linkMu.Lock()
	defer ec.linkMu.Unlock()
	return ec.linkSentLocked(ctx, p, msgID, root, at)
}

func (ec *EduPageClient) linkSentLocked(ctx context.Context, p *pendingSend, msgID, root int64, at time.Time) error {
	if _, err := ec.Main.Bridge.GetGhostByID(ctx, ec.ownID()); err != nil {
		return err // the message's sender row
	}
	db := ec.Main.Bridge.DB.Message
	existing, err := db.GetPartByMXID(ctx, p.EventID)
	if err != nil {
		return err
	}
	if existing == nil {
		if root == 0 {
			root = msgID
		}
		err = db.Insert(ctx, &database.Message{
			ID:         makeMessageID(msgID),
			MXID:       p.EventID,
			Room:       ec.portalKey(p.Portal),
			SenderID:   ec.ownID(),
			SenderMXID: p.Sender,
			Timestamp:  at,
			Metadata:   &MessageMetadata{Root: root, Own: true},
		})
		if err != nil {
			return err
		}
	}
	if !p.Acked {
		ec.sentStatus(ctx, p, msgID)
	}
	if p.Notice != "" && p.Notice != "-" {
		ec.takeBack(ctx, p)
	}
	return ec.dropPending(ctx, p.EventID)
}

func (ec *EduPageClient) sentStatus(ctx context.Context, p *pendingSend, msgID int64) {
	ec.Main.Bridge.Matrix.SendMessageStatus(ctx, &bridgev2.MessageStatus{Status: event.MessageStatusSuccess, IsCertain: true},
		&bridgev2.MessageStatusEventInfo{RoomID: p.Room, SourceEventID: p.EventID, EventType: event.EventMessage,
			MessageType: event.MsgText, Sender: p.Sender, StreamOrder: msgID})
}

func unsureTxn(evt id.EventID) string {
	sum := sha256.Sum256([]byte(evt))
	return "unsure-" + hex.EncodeToString(sum[:])[:32]
}

// notSent is what the user reads when a send whose answer was lost did not show up on EduPage.
func (ec *EduPageClient) notSent() string {
	if ec.Main.weft() {
		return "Táto správa neodišla do EduPage. Skús to znova alebo odpovedz na edupage.org."
	}
	return "This message did not reach EduPage. Send it again or answer on edupage.org."
}

// say posts the bridge bot's notice as a reply to the user's message it is about. The same txn sent again is
// the same notice, so a retry never says it twice.
func (ec *EduPageClient) say(ctx context.Context, room id.RoomID, answers id.EventID, text, txn string) (id.EventID, error) {
	mc, ok := ec.Main.Bridge.Matrix.(*matrix.Connector)
	if !ok {
		return "", errors.New("no Matrix connector")
	}
	content := map[string]any{"msgtype": "m.notice", "body": text}
	if ec.Main.weft() {
		content[keyMark] = 0
	}
	if answers != "" {
		content["m.relates_to"] = map[string]any{"m.in_reply_to": map[string]any{"event_id": answers}}
	}
	var extra []mautrix.ReqSendEvent
	if txn != "" {
		extra = append(extra, mautrix.ReqSendEvent{TransactionID: txn})
	}
	resp, err := mc.Bot.SendMessageEvent(ctx, room, event.EventMessage, content, extra...)
	if err != nil {
		return "", err
	}
	return resp.EventID, nil
}

// takeBack removes an early "did not go" of a send EduPage showed after all.
func (ec *EduPageClient) takeBack(ctx context.Context, p *pendingSend) {
	mc, ok := ec.Main.Bridge.Matrix.(*matrix.Connector)
	if !ok {
		return
	}
	notice := id.EventID(p.Notice)
	if p.Notice == "?" {
		var err error
		if notice, err = ec.say(ctx, p.Room, p.EventID, ec.notSent(), unsureTxn(p.EventID)); err != nil {
			ec.UserLogin.Log.Warn().Err(err).Msg("Failed to find an early notice")
			return
		}
	}
	if _, err := mc.Bot.RedactEvent(ctx, p.Room, notice, mautrix.ReqRedact{Reason: "odišla"}); err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("Failed to take back an early notice")
	}
}

// settlePending tells the user about sends whose answer was lost and that no poll found within unsureAfter
// of readAt (when the poll read EduPage). The row stays its day: if EduPage shows it later after all, a poll
// links it and takes the notice back.
func (ec *EduPageClient) settlePending(ctx context.Context, readAt time.Time) {
	rows, err := ec.pendingRows(ctx)
	if err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("Failed to read the sends on their way")
		return
	}
	for _, p := range rows {
		if p.Acked || (p.Notice != "" && p.Notice != "?") || !p.At.Before(readAt.Add(-unsureAfter)) {
			continue
		}
		if err = ec.setNotice(ctx, p.EventID, "?"); err != nil {
			continue
		}
		notice, err := ec.say(ctx, p.Room, p.EventID, ec.notSent(), unsureTxn(p.EventID))
		if err != nil {
			ec.UserLogin.Log.Warn().Err(err).Msg("Failed to say that a message did not go")
			continue
		}
		_ = ec.setNotice(ctx, p.EventID, string(notice))
	}
}

// linkOwnItem: the user's own item is a send from Matrix on its way or without its id, which it links now.
// Under linkMu, so a send that finishes meanwhile cannot also save it.
func (ec *EduPageClient) linkOwnItem(ctx context.Context, it *edupage.Item, root int64) bool {
	ec.linkMu.Lock()
	defer ec.linkMu.Unlock()
	if _, ok := ec.known(ctx, it.ID.Int()); ok {
		return true
	}
	parent := int64(0)
	if it.ReplyTo.Int() != 0 {
		parent = root
	}
	p := ec.matchPending(ctx, it, parent)
	if p == nil {
		return false
	}
	if err := ec.linkSentLocked(ctx, p, it.ID.Int(), root, it.Time()); err != nil {
		ec.UserLogin.Log.Warn().Err(err).Msg("Failed to link a sent message")
		return false
	}
	return true
}
