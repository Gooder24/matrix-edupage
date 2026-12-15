package connector

// Reading: EduPage asks for a read confirmation on an important message, and edupage.org sends it by itself
// once its viewer opens such a message. Weft's mode does the same when the user opens the message's thread in
// Weft, which keeps the threads really opened there (not those only marked read) in the account data
// sk.karchi.edupage.opened. The user's own confirmations are no news to them: they never come into Matrix, in
// either mode.

import (
	"context"
	"errors"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

const (
	typeOpened = "sk.karchi.edupage.opened" // Weft: {thread's first message's event: ms when first opened}
	kvOpened   = "read.opened"              // the opened threads already handled here
	readTries  = 3                          // confirmations tried per thread before it is left to edupage.org
)

// confirmReads confirms on EduPage each important message whose thread the user opened in Weft, once.
func (ec *EduPageClient) confirmReads(ctx context.Context, edu *edupage.Client) {
	opened := ec.account(ctx, typeOpened)
	if opened == nil {
		return
	}
	log := ec.UserLogin.Log
	done := map[string]bool{}
	ec.kv(ctx, kvOpened, &done)
	var mine map[int64]bool // messages the user confirmed already, by their own confirmation items
	userID := ec.userID()
	changed := false
	for key := range opened {
		if done[key] {
			continue
		}
		changed = true
		it := ec.seenItem(ctx, key)
		if it != nil && needsConfirmation(it, userID) {
			if mine == nil {
				mine = ec.ownConfirmations(ctx, userID)
			}
			if msgID := it.ID.Int(); !mine[msgID] {
				if err := edu.ConfirmRead(ctx, msgID); err != nil {
					if ec.readFails == nil {
						ec.readFails = map[string]int{}
					}
					ec.readFails[key]++
					log.Warn().Err(err).Int64("item", msgID).Int("tries", ec.readFails[key]).Msg("Failed to confirm reading on EduPage")
					if ec.readFails[key] < readTries {
						continue // tried again on the next poll
					}
				} else {
					log.Info().Int64("item", msgID).Msg("Confirmed reading on EduPage")
				}
			}
		}
		delete(ec.readFails, key)
		done[key] = true
	}
	if changed {
		if err := ec.setKV(ctx, kvOpened, done); err != nil {
			log.Warn().Err(err).Msg("Failed to keep the confirmed reads")
		}
	}
}

// seenItem is the kept EduPage item behind a thread's first message in Matrix, or nil.
func (ec *EduPageClient) seenItem(ctx context.Context, evt string) *edupage.Item {
	msg, err := ec.Main.Bridge.DB.Message.GetPartByMXID(ctx, id.EventID(evt))
	if err != nil || msg == nil || msg.Room.Receiver != ec.UserLogin.ID {
		return nil
	}
	return ec.rawItem(ctx, parseMessageID(msg.ID))
}

// needsConfirmation: someone else's important message, not removed, that the user has not confirmed on EduPage.
func needsConfirmation(it *edupage.Item, userID string) bool {
	if it.IsRemoved() || it.IsMine(userID) || it.DataString("receipt") != "1" {
		return false
	}
	confirmed, _ := it.Data()["myConfirmations"].(map[string]any)
	return confirmed["receipt"] == nil || confirmed["receipt"] == ""
}

// ownConfirmations are the ids of the messages the user's own confirmation items confirm.
func (ec *EduPageClient) ownConfirmations(ctx context.Context, userID string) map[int64]bool {
	out := map[int64]bool{}
	items, err := ec.rawItems(ctx, "confirmation")
	if err != nil {
		return out
	}
	for i := range items {
		if it := &items[i]; it.IsMine(userID) {
			out[confirmedOf(it)] = true
		}
	}
	return out
}

// confirmedOf is the message a confirmation item confirms.
func confirmedOf(it *edupage.Item) int64 {
	if p := it.ReplyTo.Int(); p != 0 {
		return p
	}
	return it.ParentID.Int()
}

// dropOwnConfirmations takes the user's own confirmations that came into Matrix before they stopped coming out of
// it again; nothing goes to EduPage. The bridge bot redacts them: Weft's Python bridge posted them as the user.
func (ec *EduPageClient) dropOwnConfirmations(ctx context.Context, userID string) {
	items, err := ec.rawItems(ctx, "confirmation")
	if err != nil {
		return
	}
	for i := range items {
		it := &items[i]
		if !it.IsMine(userID) {
			continue
		}
		msgID := makeMessageID(it.ID.Int())
		if ec.dropTried[msgID] {
			continue // refused before: not asked again on every poll
		}
		parts, err := ec.Main.Bridge.DB.Message.GetAllPartsByID(ctx, ec.UserLogin.ID, msgID)
		if err != nil || len(parts) == 0 {
			continue
		}
		portal, err := ec.Main.Bridge.GetExistingPortalByKey(ctx, parts[0].Room)
		if err != nil || portal == nil || portal.MXID == "" {
			continue
		}
		for _, part := range parts {
			_, err = ec.Main.Bridge.Bot.SendMessage(ctx, portal.MXID, event.EventRedaction,
				&event.Content{Parsed: &event.RedactionEventContent{Redacts: part.MXID}}, nil)
			if err == nil || errors.Is(err, mautrix.MNotFound) {
				err = ec.Main.Bridge.DB.Message.Delete(ctx, part.RowID)
			}
			if err != nil {
				if ec.dropTried == nil {
					ec.dropTried = map[networkid.MessageID]bool{}
				}
				ec.dropTried[msgID] = true
				ec.UserLogin.Log.Warn().Err(err).Str("item", string(msgID)).Msg("Failed to take back the user's own read confirmation")
			}
		}
	}
}
