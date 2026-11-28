package connector

// ImportWeft moves the state of Weft's Python EduPage bridge into this bridge's database, so that Weft's
// mode carries on in the same room: the login (its session and password), the room as the portal "school",
// every bridged message and notice under its EduPage id (a poll never posts one again), the people, the
// kept items, the attachments already copied, the calendar Testy's record and the handled timetable notices.
// The Python bridge's own files are only read. Run it with both bridges stopped, on a database the bridge
// has not used for this login.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"

	"github.com/Gooder24/matrix-edupage/pkg/edupage"
)

// importedSig marks a notice taken over from the Python bridge: its first poll here writes this bridge's
// signature without editing the notice.
const importedSig = "imported"

// WeftImport says where the Python bridge kept its state and whose it is.
type WeftImport struct {
	StateDir string    // its STATE_DIR: account.json and edupage.db
	User     id.UserID // the Matrix user the login belongs to
	Server   string    // the homeserver's name, for ghost IDs
}

// ImportWeft copies the Python bridge's state into db and says how much of each it took.
func ImportWeft(ctx context.Context, db *database.Database, in WeftImport) (map[string]int, error) {
	var acct struct {
		School   string `json:"school"`
		Username string `json:"username"`
		Password string `json:"password"`
		Session  string `json:"session"`
		UserID   string `json:"user_id"`
		Name     string `json:"name"`
	}
	raw, err := os.ReadFile(filepath.Join(in.StateDir, "account.json"))
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &acct); err != nil {
		return nil, fmt.Errorf("account.json: %w", err)
	}
	if acct.School == "" || acct.UserID == "" {
		return nil, errors.New("account.json has no login")
	}
	src, err := sql.Open("sqlite3", "file:"+filepath.Join(in.StateDir, "edupage.db")+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer src.Close()
	for _, table := range []string{"unnamed", "unsure"} {
		var n int
		if err = src.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, fmt.Errorf("the Python bridge still has %d sends on their way (%s); let them settle first", n, table)
		}
	}
	loginID := networkid.UserLoginID(acct.School + ":" + acct.UserID)
	if old, err := db.UserLogin.GetByID(ctx, loginID); err != nil {
		return nil, err
	} else if old != nil {
		return nil, fmt.Errorf("the login %s is already in this database", loginID)
	}
	var room string
	if err = src.QueryRowContext(ctx, `SELECT value FROM kv WHERE key='school_room'`).Scan(&room); err != nil {
		return nil, fmt.Errorf("no school room: %w", err)
	}
	room = strings.Trim(room, `"`)
	if !strings.HasPrefix(room, "!") {
		return nil, fmt.Errorf("the school room %q is no room ID", room)
	}
	count := map[string]int{}
	login := string(loginID)
	ownID := makeUserID(acct.UserID, "")
	key := networkid.PortalKey{ID: schoolPortal, Receiver: loginID}

	err = db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if err := makeTables(ctx, db); err != nil {
			return err
		}
		if u, err := db.User.GetByMXID(ctx, in.User); err != nil {
			return err
		} else if u == nil {
			if err = db.User.Insert(ctx, &database.User{MXID: in.User}); err != nil {
				return err
			}
		}
		meta := &UserLoginMetadata{School: acct.School, Username: acct.Username, Password: acct.Password, Session: acct.Session,
			UserID: acct.UserID, Backfilled: true}
		if err := db.UserLogin.Insert(ctx, &database.UserLogin{UserMXID: in.User, ID: loginID, RemoteName: acct.Name, Metadata: meta}); err != nil {
			return err
		}
		if err := db.Portal.Insert(ctx, &database.Portal{PortalKey: key, MXID: id.RoomID(room), Name: "EduPage", NameSet: true,
			RoomType: database.RoomTypeGroupDM}); err != nil {
			return err
		}
		if err := db.UserPortal.Put(ctx, &database.UserPortal{UserMXID: in.User, LoginID: loginID, Portal: key}); err != nil {
			return err
		}

		// The people: every ghost the Python bridge made, then any sender only the items name.
		ghosts := map[networkid.UserID]bool{}
		addGhost := func(gid networkid.UserID, name string) error {
			if gid == "" || ghosts[gid] {
				return nil
			}
			ghosts[gid] = true
			count["ghosts"]++
			return db.Ghost.Insert(ctx, &database.Ghost{ID: gid, Name: name, NameSet: name != ""})
		}
		rows, err := src.QueryContext(ctx, `SELECT mxid, name FROM ghosts`)
		if err != nil {
			return err
		}
		prefix, suffix := "@edupage_", ":"+in.Server
		for rows.Next() {
			var mxid, name string
			if err = rows.Scan(&mxid, &name); err != nil {
				rows.Close()
				return err
			}
			if strings.HasPrefix(mxid, prefix) && strings.HasSuffix(mxid, suffix) {
				if err = addGhost(networkid.UserID(strings.TrimSuffix(strings.TrimPrefix(mxid, prefix), suffix)), name); err != nil {
					rows.Close()
					return err
				}
			}
		}
		rows.Close()
		if err = addGhost(ownID, acct.Name); err != nil {
			return err
		}
		if err = addGhost(schoolGhost, "EduPage"); err != nil {
			return err
		}

		// The kept items, which also say who wrote each message and when.
		items := map[int64]*edupage.Item{}
		rows, err = src.QueryContext(ctx, `SELECT id, typ, item FROM raw`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var rid int64
			var typ, item string
			if err = rows.Scan(&rid, &typ, &item); err != nil {
				rows.Close()
				return err
			}
			var it edupage.Item
			if json.Unmarshal([]byte(item), &it) == nil {
				items[rid] = &it
			}
			if _, err = db.Exec(ctx, `INSERT INTO edupage_raw (login, id, typ, item) VALUES ($1, $2, $3, $4)
				ON CONFLICT (login, id) DO UPDATE SET typ=excluded.typ, item=excluded.item`, login, fmt.Sprint(rid), typ, item); err != nil {
				rows.Close()
				return err
			}
			count["raw"]++
		}
		rows.Close()

		senderOf := func(it *edupage.Item, notice bool) networkid.UserID {
			switch {
			case it == nil, notice:
				return schoolGhost // the Python bridge wrote every notice as the "EduPage" ghost
			case it.IsMine(acct.UserID):
				return ownID
			}
			return makeUserID(string(it.Owner), string(it.OwnerName))
		}
		insert := func(mid int64, evt string, meta *MessageMetadata, notice bool) error {
			it := items[mid]
			sender := senderOf(it, notice)
			if err := addGhost(sender, ""); err != nil {
				return err
			}
			mxid := in.User
			if sender != ownID {
				mxid = id.UserID(prefix + string(sender) + suffix)
			}
			at := time.Now()
			if it != nil && !it.Time().IsZero() {
				at = it.Time()
			}
			if it != nil && meta.Root == mid && !notice {
				meta.Owner, meta.Audience, meta.Own = string(it.Owner), edupage.ReplyAudience(it, acct.UserID), it.IsMine(acct.UserID)
			}
			return db.Message.Insert(ctx, &database.Message{ID: makeMessageID(mid), MXID: id.EventID(evt), Room: key,
				SenderID: sender, SenderMXID: mxid, Timestamp: at, Metadata: meta})
		}
		rows, err = src.QueryContext(ctx, `SELECT id, root, event_id FROM items ORDER BY id`)
		if err != nil {
			return err
		}
		type msg struct {
			id, root int64
			evt      string
		}
		var msgs []msg
		for rows.Next() {
			var m msg
			if err = rows.Scan(&m.id, &m.root, &m.evt); err != nil {
				rows.Close()
				return err
			}
			msgs = append(msgs, m)
		}
		rows.Close()
		for _, m := range msgs {
			if err = insert(m.id, m.evt, &MessageMetadata{Root: m.root}, false); err != nil {
				return fmt.Errorf("message %d: %w", m.id, err)
			}
			count["messages"]++
		}
		rows, err = src.QueryContext(ctx, `SELECT id, event_id FROM notices ORDER BY id`)
		if err != nil {
			return err
		}
		msgs = msgs[:0]
		for rows.Next() {
			var m msg
			if err = rows.Scan(&m.id, &m.evt); err != nil {
				rows.Close()
				return err
			}
			msgs = append(msgs, m)
		}
		rows.Close()
		for _, m := range msgs {
			if err = insert(m.id, m.evt, &MessageMetadata{Sig: importedSig}, true); err != nil {
				return fmt.Errorf("notice %d: %w", m.id, err)
			}
			count["notices"]++
		}

		rows, err = src.QueryContext(ctx, `SELECT url, file FROM attachments`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var u, file string
			if err = rows.Scan(&u, &file); err != nil {
				rows.Close()
				return err
			}
			if _, err = db.Exec(ctx, `INSERT INTO edupage_attachment (login, url, file) VALUES ($1, $2, $3)
				ON CONFLICT (login, url) DO UPDATE SET file=excluded.file`, login, u, file); err != nil {
				rows.Close()
				return err
			}
			count["attachments"]++
		}
		rows.Close()

		// Kept the same way here: the calendar Testy's record and what the timetable was asked about.
		for _, k := range []string{"tests_calendar", "timetable_notice", "timetable_tries", "timetable_subjects"} {
			var v string
			if err = src.QueryRowContext(ctx, `SELECT value FROM kv WHERE key=$1`, k).Scan(&v); errors.Is(err, sql.ErrNoRows) {
				continue
			} else if err != nil {
				return err
			}
			if !json.Valid([]byte(v)) {
				return fmt.Errorf("kv %s is not JSON", k)
			}
			if _, err = db.Exec(ctx, `INSERT INTO edupage_kv (login, key, value) VALUES ($1, $2, $3)
				ON CONFLICT (login, key) DO UPDATE SET value=excluded.value`, login, k, v); err != nil {
				return err
			}
			count["kv"]++
		}
		return nil
	})
	return count, err
}
