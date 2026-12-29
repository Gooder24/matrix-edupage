package connector

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

const (
	// Each homework's material is read once; a handful per poll keeps a fresh login's backfill gentle.
	materialsPerPoll = 5
	// Material is read only for recent homework: older notices come without it.
	materialDays = 14
	// Optional notices are about today; turning them on does not replay the whole school year.
	optionalMaxAge = 24 * time.Hour
)

func (ec *EduPageClient) pollLoop(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	healthy := false
	refused := 0 // refusals of the stored password in a row
	for {
		err := ec.poll(ctx)
		wait := ec.Main.Config.PollInterval
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Warn().Err(err).Msg("EduPage poll failed")
			healthy = false
			if errors.Is(err, errRefused) {
				refused++
				wait = max(wait, refusedWait(refused))
				if refused == 1 { // one refusal may be EduPage's own trouble: the user is asked only after the second
					ec.reportError(errors.New("it refused the stored sign-in once, trying again"))
					break
				}
			}
			ec.reportError(err)
			if errors.Is(err, ErrNeedsLogin) && !errors.Is(err, errRefused) {
				return
			}
		case !healthy:
			healthy = true
			ec.UserLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
		}
		if err == nil {
			refused = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refusedWait is how long the poll waits after the n-th refusal of the stored password in a row: soon once, then
// ever less often, so a password that really changed is not tried all day (EduPage may lock the account).
func refusedWait(n int) time.Duration {
	switch n {
	case 1:
		return 0
	case 2:
		return time.Hour
	default:
		return 6 * time.Hour
	}
}

func schoolYearStart(today time.Time) time.Time {
	year := today.Year()
	if today.Month() < time.September {
		year--
	}
	return time.Date(year, time.September, 1, 0, 0, 0, 0, edupage.Location)
}

func (ec *EduPageClient) poll(ctx context.Context) error {
	cfg := ec.Main.Config
	backfilled, pending := ec.meta().progress()
	today := time.Now().In(edupage.Location)
	since := today.AddDate(0, 0, -cfg.RecentDays)
	if !backfilled {
		since = schoolYearStart(today)
		if cfg.InitialDays > 0 {
			since = today.AddDate(0, 0, -cfg.InitialDays)
		}
	}
	if !pending.IsZero() && pending.Before(since) {
		since = pending // something is not in Matrix yet, a notice waits, or the homeserver was away
	}
	if err := ec.homeserverAnswers(ctx); err != nil {
		// Nothing is read, queued or counted while the homeserver is away: every waiting item keeps
		// holding the reads back, and the first poll after it reads back to where the outage began, however
		// long it lasted (also across a restart: the place is saved with the login, again until that works).
		if !since.Equal(pending) || ec.unsaved {
			m := ec.meta()
			m.mu.Lock()
			m.Pending = since.Unix()
			m.mu.Unlock()
			ec.unsaved = ec.save(ctx) != nil
		}
		return fmt.Errorf("%w: %w", errHomeserverAway, err)
	}
	if ec.unsaved { // before EduPage is read: a read that fails must not keep the old place in the database
		ec.unsaved = ec.save(ctx) != nil
	}
	var items []edupage.Item
	var edu *edupage.Client
	readAt := time.Now() // a send is judged by what EduPage showed then, not by when the poll ends
	err := ec.withSession(ctx, func(c *edupage.Client) (err error) {
		edu = c
		items, err = c.Everything(ctx, since)
		return err
	})
	if err != nil {
		return err
	}
	ec.setTeachers(edu.Teachers())
	ec.setSchool(edu.Recipients())
	sort.SliceStable(items, func(i, j int) bool {
		ti, tj := items[i].Time(), items[j].Time()
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return items[i].ID.Int() < items[j].ID.Int()
	})
	if err = ec.keepRaw(ctx, items); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to keep the items read")
	}
	if ec.Main.weft() {
		ec.readPrefs(ctx)
		ec.nudgeTimetable(ctx, items)
	}
	ec.readMaterials(ctx, items)
	ec.roomsDown, ec.failedNow, ec.slowNow = false, map[networkid.PortalKey]bool{}, 0
	if ec.tries == nil {
		ec.tries, ec.roomFails = map[int64]int{}, map[networkid.PortalKey]int{}
	}
	var back horizon
	seen := ec.queueMessages(ctx, items, &back)
	err = ec.queueNotices(ctx, items, seen, &back)
	if err != nil {
		// A poll that stopped half way keeps everything it did not get to: it reads from where it started
		// again, and also from what it found that is older still.
		back.hold(since)
		if !pending.IsZero() {
			back.hold(pending)
		}
	}
	if err == nil {
		ec.settlePending(ctx, readAt)
		ec.dropOwnConfirmations(ctx, ec.userID())
		if ec.Main.weft() {
			ec.weftAfterPoll(ctx, edu, items)
		}
	}
	if !backfilled || !back.t.Equal(pending) || ec.unsaved {
		m := ec.meta()
		m.mu.Lock()
		m.Backfilled, m.Pending = backfilled || err == nil, 0
		if !back.t.IsZero() {
			m.Pending = back.t.Unix()
		}
		m.mu.Unlock()
		saveErr := ec.save(ctx)
		ec.unsaved = saveErr != nil // the next poll saves again, else the database keeps an old place
		if err == nil {
			err = saveErr
		}
	}
	return err
}

// horizon is how far back the next poll reads: to the oldest item that is not in Matrix yet (events are
// queued, not delivered, and a restart before they land must not skip them) or that still waits.
type horizon struct{ t time.Time }

func (h *horizon) hold(t time.Time) {
	if h.t.IsZero() || t.Before(h.t) {
		h.t = t
	}
}

// maxTries: an item that is still not in Matrix after this many polls in which the homeserver answered
// (bridgev2 or the homeserver refuses it) no longer holds the reads back and is queued less and less often.
const maxTries = 12

// undelivered counts another poll in which the homeserver answered but the item is not in Matrix, and holds
// the reads back to it. A poll whose homeserver does not answer counts nothing (poll, room).
func (ec *EduPageClient) undelivered(back *horizon, it *edupage.Item) {
	id := it.ID.Int()
	ec.tries[id]++
	if ec.tries[id] <= maxTries {
		back.hold(it.Time())
	}
}

// room makes sure the portal's room exists before an item is queued into it. ok is false when the item
// is not queued now: the filter does not want the chat (nothing waits), the homeserver refused the room
// or failed on it (the item waits like one not delivered), or the homeserver did not answer (the item
// waits, and the rest of the poll makes no new rooms; items in rooms that exist go on).
func (ec *EduPageClient) room(ctx context.Context, key networkid.PortalKey, back *horizon, it *edupage.Item) bool {
	if answered, failed := ec.failedNow[key]; failed {
		// Its room already failed in this poll; one try a poll is enough.
		if answered {
			ec.undelivered(back, it)
		} else {
			back.hold(it.Time())
		}
		return false
	}
	if ec.slowNow > 1 && ec.roomFails[key] >= maxTries {
		back.hold(it.Time()) // two chats that keep getting no answer already failed in this poll
		return false
	}
	ensure := ec.ensureRoom
	if ec.ensure != nil {
		ensure = ec.ensure
	}
	err := ensure(ctx, key)
	switch {
	case errors.Is(err, errFiltered):
		return false
	case errors.Is(err, errTransient) && ec.roomsDown:
		back.hold(it.Time())
		return false
	case errors.Is(err, errTransient):
		// No answer. While this chat is new to failing, that means the homeserver is down, and the poll
		// makes no more rooms. A chat that keeps getting no answer stops holding back the others after a
		// few polls; once two such chats failed in a poll, the others like them wait for the next one.
		zerolog.Ctx(ctx).Warn().Err(err).Str("portal", string(key.ID)).Msg("The homeserver did not make a room")
		ec.failedNow[key] = false
		if ec.roomFails[key] < maxTries {
			ec.roomFails[key]++
			ec.roomsDown = true
		} else {
			ec.slowNow++
		}
		back.hold(it.Time())
		return false
	case err == nil:
		delete(ec.roomFails, key)
		ec.undelivered(back, it) // queued, not in Matrix yet
		return true
	default:
		// The homeserver answered: it refused this room or failed on it. Other chats go on.
		zerolog.Ctx(ctx).Warn().Err(err).Str("portal", string(key.ID)).Msg("The homeserver refused a room; the next poll tries again")
		ec.failedNow[key] = true
		ec.undelivered(back, it)
		return false
	}
}

// setTeachers replaces the people the user can start a message to; one who left is gone at once.
func (ec *EduPageClient) setTeachers(list []edupage.Contact) {
	now := map[networkid.UserID]bool{}
	for _, t := range list {
		id := makeUserID(t.ID, t.Name)
		now[id] = true
		ec.teachers.Store(id, t)
	}
	ec.teachers.Range(func(k, _ any) bool {
		if !now[k.(networkid.UserID)] {
			ec.teachers.Delete(k)
		}
		return true
	})
}

// threadInfo is where a bridged message of this poll went, for its replies queued in the same poll.
type threadInfo struct {
	root   int64
	portal networkid.PortalKey
}

var reNumeric = regexp.MustCompile(`^\d+$`)

// counterpart is the portal of a thread's first message: the person who wrote it, or for one the user
// wrote, the person or group it went to.
func (ec *EduPageClient) counterpart(it *edupage.Item, userID string) networkid.PortalID {
	if ec.Main.weft() {
		return schoolPortal // Weft has all of EduPage in one room
	}
	if !it.IsMine(userID) {
		return personPortal(makeUserID(string(it.Owner), string(it.OwnerName)))
	}
	to := makeUserID(string(it.User), string(it.UserName))
	if edupageID(to) != "" {
		if it.UserName != "" {
			ec.names.Store(to, string(it.UserName))
		}
		return personPortal(to)
	}
	id := groupPortal(string(to))
	if it.UserName != "" {
		ec.groups.Store(id, string(it.UserName))
	}
	return id
}

func (ec *EduPageClient) known(ctx context.Context, id int64) (*threadInfo, bool) {
	msg, err := ec.Main.Bridge.DB.Message.GetFirstPartByID(ctx, ec.UserLogin.ID, makeMessageID(id))
	if err != nil || msg == nil {
		return nil, false
	}
	root := msg.Metadata.(*MessageMetadata).Root
	if root == 0 {
		root = id
	}
	return &threadInfo{root: root, portal: msg.Room}, true
}

// queueMessages bridges new messages oldest first; a reply waits for its thread's first message, also
// when EduPage dates the reply earlier. It returns where each message went.
func (ec *EduPageClient) queueMessages(ctx context.Context, items []edupage.Item, back *horizon) map[int64]*threadInfo {
	m := ec.meta()
	m.mu.Lock()
	userID, school := m.UserID, m.School
	m.mu.Unlock()
	batch := map[int64]*edupage.Item{}
	for i := range items {
		if items[i].Type == "sprava" && !items[i].IsRemoved() && reNumeric.MatchString(string(items[i].ID)) {
			batch[items[i].ID.Int()] = &items[i]
		}
	}
	seen := map[int64]*threadInfo{}
	settle := map[networkid.PortalKey]networkid.MessageID{}
	settleBefore := time.Now().AddDate(0, 0, -ec.Main.Config.SettleDays)
	visiting, queuedNow := map[int64]bool{}, map[int64]bool{}
	var bridge func(it *edupage.Item)
	bridge = func(it *edupage.Item) {
		id := it.ID.Int()
		if _, ok := seen[id]; ok || visiting[id] {
			return
		}
		if info, ok := ec.known(ctx, id); ok {
			seen[id] = info
			delete(ec.tries, id)
			return
		}
		visiting[id] = true
		parent := it.ReplyTo.Int()
		if p, ok := batch[parent]; ok {
			bridge(p) // the thread's first message goes first, however EduPage dated it
		}
		if _, ok := seen[id]; ok {
			return
		}
		_, parentKnown := seen[parent]
		if !parentKnown {
			_, parentKnown = ec.known(ctx, parent)
		}
		// Helper copies exist only to notify people; the real reply is the item they point to.
		if it.Helper != "" && it.Helper != "0" && parent != 0 && (batch[parent] != nil || parentKnown) {
			return
		}
		info := &threadInfo{root: id}
		if parent != 0 {
			info.root = parent
			if p, ok := seen[parent]; ok {
				info.root, info.portal = p.root, p.portal
			} else if p, ok := ec.known(ctx, parent); ok {
				info.root, info.portal = p.root, p.portal
			}
		}
		if info.portal.ID == "" {
			info.portal = ec.portalKey(ec.counterpart(it, userID))
		}
		if it.IsMine(userID) && ec.linkOwnItem(ctx, it, info.root) {
			// Written in Matrix and already in its room: only its id was missing.
			if p, ok := ec.known(ctx, id); ok {
				info = p
			}
			seen[id] = info
			delete(ec.tries, id)
			return
		}
		seen[id] = info
		if n := ec.tries[id]; n > maxTries && n&(n-1) != 0 {
			// Past the cap it is tried again only in polls 16, 32, 64… so a lasting refusal costs little and
			// one that ends still lets it through. Its replies meanwhile come alone, in its room.
			ec.tries[id]++
			return
		}
		// A reply whose thread's first message is queued in this poll waits for it to be in Matrix, or
		// it would come without its link; once that message gave up, the reply comes alone.
		waitRoot := info.root != id && queuedNow[info.root] && ec.tries[info.root] <= maxTries
		if !ec.room(ctx, info.portal, back, it) {
			return
		}
		ec.queueMessage(it, info, school, userID, waitRoot)
		queuedNow[id] = true
		if it.Time().Before(settleBefore) {
			settle[info.portal] = makeMessageID(id)
		}
	}
	for i := range items {
		if it := batch[items[i].ID.Int()]; it == &items[i] {
			bridge(it)
		}
	}
	// History shows up like on edupage.org: there, but already read.
	for portal, last := range settle {
		ec.UserLogin.QueueRemoteEvent(&simplevent.Receipt{
			EventMeta:  simplevent.EventMeta{Type: bridgev2.RemoteEventReadReceipt, PortalKey: portal, Sender: ec.sender(userID, "")},
			LastTarget: last,
		})
	}
	return seen
}

var errRootMissing = fmt.Errorf("%w: its thread's first message is not in Matrix yet", bridgev2.ErrIgnoringRemoteEvent)

func (ec *EduPageClient) queueMessage(it *edupage.Item, info *threadInfo, school, userID string, waitRoot bool) {
	id := it.ID.Int()
	item := *it
	sender := ec.sender(string(it.Owner), string(it.OwnerName))
	if it.IsMine(userID) {
		sender = ec.sender(userID, "") // also the owner's "Only…" alias
	}
	ec.UserLogin.QueueRemoteEvent(&simplevent.Message[*edupage.Item]{
		EventMeta: simplevent.EventMeta{
			Type:        bridgev2.RemoteEventMessage,
			PortalKey:   info.portal,
			Sender:      sender,
			Timestamp:   it.Time(),
			StreamOrder: id,
		},
		ID:   makeMessageID(id),
		Data: &item,
		ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, it *edupage.Item) (*bridgev2.ConvertedMessage, error) {
			if waitRoot {
				if root, err := ec.Main.Bridge.DB.Message.GetFirstPartByID(ctx, ec.UserLogin.ID, makeMessageID(info.root)); err != nil || root == nil {
					return nil, errRootMissing // the next poll queues it again
				}
			}
			return ec.convertMessage(it, info.root, school, userID), nil
		},
	})
}

var schoolTypes = map[string]bool{"znamka": true, "signin": true, "event": true, "homework": true, "confirmation": true}

// schoolNotice: every announcement type, also future ones with text; not chat messages, substitutions
// (the timetable has them) or the optional arrival and meal notices.
func schoolNotice(it *edupage.Item) bool {
	switch kind := string(it.Type); kind {
	case "", "sprava", "substitution", "pipnutie", "strava_vydaj":
		return false
	default:
		return schoolTypes[kind] || it.Message() != ""
	}
}

func (ec *EduPageClient) optional(it *edupage.Item) bool {
	if ec.Main.weft() {
		return (it.Type == "pipnutie" && ec.wft.prefs["arrivals"]) || (it.Type == "strava_vydaj" && ec.wft.prefs["meals"])
	}
	return (it.Type == "pipnutie" && ec.Main.Config.Arrivals) || (it.Type == "strava_vydaj" && ec.Main.Config.Meals)
}

func (ec *EduPageClient) needsMaterial(it *edupage.Item) bool {
	return it.HomeworkSuperID() != "" && it.Homework != nil && !it.IsRemoved() &&
		time.Since(it.Time()) < materialDays*24*time.Hour
}

// onSchoolSite: the address is on the school's own pages.
func (ec *EduPageClient) onSchoolSite(src string) bool {
	ec.mu.Lock()
	c := ec.edu
	ec.mu.Unlock()
	return c == nil || c.SameSite(c.Resolve(src))
}

// readMaterials reads the cards of recent homework not read yet; a failure is tried again next poll.
func (ec *EduPageClient) readMaterials(ctx context.Context, items []edupage.Item) {
	m := ec.meta()
	done := 0
	for i := len(items) - 1; i >= 0 && done < materialsPerPoll; i-- {
		it := &items[i]
		if !ec.needsMaterial(it) {
			continue
		}
		if _, ok := m.material(it.HomeworkSuperID()); ok {
			continue
		}
		done++
		var mat *edupage.Material
		err := ec.withSession(ctx, func(c *edupage.Client) (err error) {
			mat, err = c.Material(ctx, it.Homework)
			return err
		})
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Str("superid", it.HomeworkSuperID()).Msg("Failed to read homework material")
			continue
		}
		meta := &MaterialMeta{Text: mat.Text}
		copied := true
		for _, f := range mat.Files {
			fm := FileMeta{Name: f.Name, Src: f.Src}
			if ec.Main.weft() {
				// Weft lists a notice's files in it: copied now, once. One EduPage would not give is tried again
				// next poll; one too large or off the school's pages stays out.
				c, err := ec.copyFile(ctx, f.Src, f.Name)
				switch {
				case err == nil:
					fm.Copy = c
				case errors.Is(err, edupage.ErrTooLarge), !ec.onSchoolSite(f.Src):
					continue
				default:
					zerolog.Ctx(ctx).Warn().Err(err).Str("file", f.Name).Msg("Failed to copy a homework file")
					copied = false
				}
			}
			meta.Files = append(meta.Files, fm)
		}
		if !copied {
			continue
		}
		m.setMaterial(it.HomeworkSuperID(), meta)
	}
	if done > 0 {
		if err := ec.save(ctx); err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to save homework material")
		}
	}
}

// queueNotices bridges new and changed notices. A notice that has to wait (for its material, the
// message it confirms or a file) holds the reads back, so later polls read back far enough.
func (ec *EduPageClient) queueNotices(ctx context.Context, items []edupage.Item, seen map[int64]*threadInfo, back *horizon) error {
	// Only for two weeks: a confirmation of a message that never comes must not stretch every poll.
	wait := func(it *edupage.Item) {
		if t := it.Time(); time.Since(t) < materialDays*24*time.Hour {
			back.hold(t)
		}
	}
	m := ec.meta()
	m.mu.Lock()
	userID, school := m.UserID, m.School
	m.mu.Unlock()
	for i := range items {
		it := &items[i]
		if !reNumeric.MatchString(string(it.ID)) || it.IsRemoved() {
			continue
		}
		optional := ec.optional(it)
		if !schoolNotice(it) && !(optional && time.Since(it.Time()) < optionalMaxAge) {
			continue
		}
		var material *MaterialMeta
		if ec.needsMaterial(it) {
			var ok bool
			if material, ok = m.material(it.HomeworkSuperID()); !ok {
				wait(it) // its material comes on a later poll
				continue
			}
		}
		n := ec.buildNotice(it, school, material)
		portal := ec.portalKey(schoolPortal)
		var replyTo int64
		if it.Type == "confirmation" && it.IsMine(userID) {
			continue // the user's own reading (dropOwnConfirmations takes back the ones bridged before)
		}
		if it.Type == "confirmation" {
			parent := it.ReplyTo.Int()
			if parent == 0 {
				parent = it.ParentID.Int()
			}
			thread, ok := seen[parent]
			if !ok {
				if thread, ok = ec.known(ctx, parent); !ok {
					wait(it) // until the message it confirms is bridged
					continue
				}
			}
			if it.DataString("receipt") == "" {
				continue
			}
			portal, replyTo = thread.portal, parent
		}
		sender := ec.sender(schoolGhost, "")
		if schoolNotice(it) && !ec.Main.weft() { // Weft's mode: every notice is the "EduPage" ghost's, as in Weft's Python bridge
			sender = ec.sender(string(it.Owner), string(it.OwnerName))
			if it.IsMine(userID) {
				sender = ec.sender(userID, "")
			}
		}
		id := it.ID.Int()
		existing, err := ec.Main.Bridge.DB.Message.GetAllPartsByID(ctx, ec.UserLogin.ID, makeMessageID(id))
		if err != nil {
			return err
		}
		base := simplevent.EventMeta{PortalKey: portal, Sender: sender, Timestamp: it.Time(), StreamOrder: id}
		if len(existing) > 0 {
			delete(ec.tries, id)
			if adopted, err := ec.adoptImported(ctx, existing, n.sig); err != nil {
				return err
			} else if adopted || noticeUpToDate(existing, n.sig) {
				continue
			}
			if len(n.files) > 0 {
				wait(it) // its files are tried again on the next poll
			}
			base.Type, base.Timestamp = bridgev2.RemoteEventEdit, time.Now()
			ec.UserLogin.QueueRemoteEvent(&simplevent.Message[*notice]{
				EventMeta: base, ID: makeMessageID(id), TargetMessage: makeMessageID(id), Data: n,
				ConvertEditFunc: ec.convertNoticeEdit,
			})
			continue
		}
		if !ec.room(ctx, portal, back, it) {
			continue
		}
		if len(n.files) > 0 {
			wait(it) // a file that fails is tried again on the next poll, also for an old notice
		}
		base.Type = bridgev2.RemoteEventMessage
		ec.UserLogin.QueueRemoteEvent(&simplevent.Message[*notice]{
			EventMeta: base, ID: makeMessageID(id), Data: n,
			ConvertMessageFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, n *notice) (*bridgev2.ConvertedMessage, error) {
				return ec.convertNotice(ctx, intent, n, replyTo)
			},
		})
	}
	return nil
}

// adoptImported gives a notice taken over from Weft's Python bridge this bridge's signature, unedited.
func (ec *EduPageClient) adoptImported(ctx context.Context, parts []*database.Message, sig string) (bool, error) {
	for _, p := range parts {
		if meta, ok := p.Metadata.(*MessageMetadata); ok && p.PartID == "" && meta.Sig == importedSig {
			meta.Sig = sig
			return true, ec.Main.Bridge.DB.Message.Update(ctx, p)
		}
	}
	return false, nil
}
