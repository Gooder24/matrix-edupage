# matrix-edupage

A Matrix ↔ [EduPage](https://www.edupage.org) puppeting bridge, built on [mautrix-go](https://github.com/mautrix/go)'s
bridgev2 framework. It bridges the messages of a school's EduPage (pupils, parents and teachers write to
each other there) and its notices: grades, homework, sign-ups, events and read confirmations.

It is not part of the mautrix project, nor of EduPage or aSc Applied Software Consultants. Issues go to this
repository.

**Status:** early. Everything in [ROADMAP.md](ROADMAP.md) is covered by an end-to-end test against a fake
EduPage and a throwaway homeserver; this Go bridge has not yet run against a real school. Its protocol is
ported from the Python library [edupage-api](https://github.com/EdupageAPI/edupage-api), which has no Go
counterpart.

## How it works

* **Sign-in** is the same as on edupage.org: user name, password and optionally the school (the first part
  of `<school>.edupage.org`; without it EduPage's `login1` finds the school). When EduPage asks for a second
  factor there are two login flows: *password* waits until the sign-in is confirmed in the EduPage app,
  *password_code* has EduPage mail a code and asks for it. A captcha (after too many wrong passwords) has to
  be solved once on edupage.org.
* **Session:** the bridge keeps EduPage's session cookie and, to sign in again when it expires, the password,
  in its database. When EduPage refuses it twice in a row the login goes to
  `BAD_CREDENTIALS` and you sign in again; the bridge also keeps trying it, after an hour and then every six hours, so
  a refusal that was EduPage's own trouble ends by itself.
* **Polling:** EduPage has no push, so the bridge reads the timeline every `poll_interval` (5 min by
  default), re-reading the last `recent_days` days so that changed notices arrive as edits. The first poll
  after signing in reads the whole school year once.
* **Rooms:** every person you write with gets a direct chat. A thread on EduPage is the first message and its
  replies, which arrive as Matrix replies to it; a message you sent to a class or a group has its own room.
  Notices go to one room, *EduPage*, each from the teacher who wrote it, with a link to the page where it is
  answered (signing up or confirming stays on EduPage).
* **Files:** attachments of messages are links to EduPage (they need its session to open); the material of a
  recent homework (its text and files, read once) comes with the homework notice, the files as Matrix media.
* **Sending:** in a person's room a message starts a new EduPage message to them (a pupil alone, without
  their parents); a Matrix reply answers in that thread, also in a class room. Files go up as EduPage's own
  form uploads them (25 MB each). EduPage has no edits, deletions, reactions, typing or read receipts for
  messages, so the rooms say so.
* **New chats:** the contact list (`contacts`, `search_users`) is whom EduPage lets you write to, by your
  role: a pupil gets their class, their subject groups, their classmates and the teachers; a teacher every
  class, group, pupil and parent, the other teachers, all teachers and all pupils; a parent the teachers. A
  person's chat starts with `create_dm`. A new message to several of them, or to a class or group, is
  `create_group` of type `message` with the contact ids as participants (`studtrieda7` a class,
  `studplan12` a group, `studentonly5` or the pupil's ghost `student5` a pupil alone, `ucitel3` a
  teacher, `rodic9` a parent, `ucitel*` and `studentonly*` everyone). The parents come with a contact's
  second identifier, EduPage's own id after `edupage:` (`edupage:Trieda7`, `edupage:Student5`); a
  pupil's parents only so, as `student5` is the pupil's ghost. `resolve_identifier` and `create_dm` take the same ids, several joined by `;`.
  One person gets their own chat (a pupil one chat, whether written to alone or as their messages come);
  a class, a group, several recipients or a pupil with the parents get a room whose every message starts
  a new EduPage message to all of them, checked against what the signed-in account may write to, as the
  school's data stood at its sign-in, before any file goes up. A teacher's new message can carry
  edupage.org's choices as
  `"io.github.gooder24.edupage.options": {"important": true, "replies": "all" | "author" | "none"}`
  (a read confirmation; who may answer; without it none and everyone). A room the bridge made for a
  message you sent to a class only answers in its threads.

## Setup

You need Go 1.26 or newer and a Matrix homeserver that supports application services.

```sh
go build -o matrix-edupage ./cmd/matrix-edupage
./matrix-edupage -e                 # writes config.yaml from the example
$EDITOR config.yaml                 # homeserver, database, permissions; the network section is optional
./matrix-edupage -g                 # writes registration.yaml; add it to your homeserver
./matrix-edupage
```

Then send `login` to the bridge bot (`@edupagebot:your.server`) and follow its instructions, or use the
bridgev2 provisioning API (`/_matrix/provision/v3/login/start/password`). Turn on double puppeting if your
own EduPage messages should come from your Matrix account rather than from a ghost.

### With Beeper

Like any bridgev2 bridge, it can run on your own machine and connect to your Beeper account with
[bbctl](https://github.com/beeper/bridge-manager):

```sh
bbctl login
bbctl config --type bridgev2 -o config.yaml sh-edupage
./matrix-edupage -c config.yaml
```

bbctl writes everything except the `network` section; the bridge adds it with its defaults when it first
starts. This path has not been tried yet; reports are welcome.

## Configuration

The `network` section of `config.yaml`:

| Key | Default | Meaning |
|---|---|---|
| `edupage_url` | `https://{school}.edupage.org` | Where a school's EduPage is. Change only for testing. |
| `poll_interval` | `5m` | How often to read EduPage. |
| `recent_days` | `7` | Days each poll re-reads, for changed notices. |
| `initial_days` | `0` | Days the first poll reads; 0 is the whole school year. |
| `settle_days` | `7` | On that first poll, older messages are marked read (with double puppeting). |
| `arrivals`, `meals` | `false` | Bridge arrival and meal notices too (EduPage sends many). |
| `max_file_size` | 25 MiB | Larger files are not bridged. |
| `weft.enabled` | `false` | Weft's mode (below). |
| `weft.calendar_url` | | Weft's calendar service, for the calendar "Testy". |
| `weft.timetable_url`, `weft.timetable_token` | | The timetable backend asked to read EduPage again after a substitution. |

## Weft's mode

This bridge replaces the Python bridge of [Weft](https://github.com/Gooder24/weft). By default each person
has their own room and sending works the Matrix way: a message in a person's room goes to that person, a reply
answers its thread, a file is its own media event, and "new message to a class" is the contact list with
`create_group`. Ghost IDs (`edupage_ucitel123`) are the same in both modes, and content keys under
`sk.karchi.edupage.*` (`kind`, `to`, `actions`, `signin`) carry what Weft draws; other clients ignore them.

`network.weft.enabled: true` gives Weft the Matrix contract of its Python bridge instead:

- All of EduPage is one room "EduPage" (portal `school`): messages as threads whose replies answer the
  thread's first message, notices with their files copied into one event (`sk.karchi.edupage.files`), the
  item id as `sk.karchi.edupage` on every bridged event (0 on the bridge bot's own notices).
- A message from Weft says whom it goes to: `sk.karchi.edupage.recipient` (a ghost),
  `sk.karchi.edupage.recipients` (EduPage's ids from the list below) with a teacher's
  `sk.karchi.edupage.options`, and on a reply `sk.karchi.edupage.reply_to: "all"` for everyone the thread
  went to. Why one did not go is the bot's reply in Slovak.
- `GET /_matrix/provision/v3/weft/contacts` lists the teachers, the user's role and every recipient a new
  message may have; `POST /_matrix/provision/v3/weft/attachment {url}` copies one attachment of a message into
  Matrix when Weft shows it.
- With double puppeting it keeps the user's account data: the grade book (`sk.karchi.edupage.grades`),
  teachers' colours (`.people`), which subjects and notices are the user's (`.facts`, read with `.rules`),
  whom a thread's replies may go to (`.replies`), which important messages the user confirmed reading, on EduPage
  too (`.read`); it reads `.prefs` for arrivals and meals.
- `calendar_url`: the upcoming tests go into Weft's calendar "Testy" at their lesson. `timetable_url` and
  `timetable_token`: a new substitution or school event asks the timetable backend to read EduPage again.

`weft-import` (`go build ./cmd/weft-import`) takes over a running Weft: with both bridges stopped,
`weft-import -db bridge.db -state <the Python bridge's STATE_DIR> -user @you:server` copies the login, the
room, every bridged message and notice, the people, the kept items, the copied attachments and the calendar's
record into the bridge's database, so the bridge carries on in the same room without posting anything again.
The Python bridge's files are only read; going back to it means starting it again, and it posts what came
meanwhile once more.

A send is written down before it goes, so a lost answer never sends it twice: a poll that finds it gives the
✓, and after ten minutes without it the user is told it did not go (taken back if it shows up later).

## Tests

```sh
go test ./...                                         # unit tests; the end-to-end test is skipped
TUWUNEL=/path/to/tuwunel go test ./tests/e2e -v       # bridge + throwaway Tuwunel + fake EduPage
```

The end-to-end test starts the bridge as its own process between a temporary
[Tuwunel](https://github.com/matrix-construct/tuwunel) homeserver and `internal/fakeedupage`, signs in
(password, school found through login1, confirmation in the app, mailed code, an expired session, a changed
password) and checks messages, notices, sending, room features and the teacher search; `TestWeft` runs Weft's mode
with stand-ins for Weft's calendar and the timetable backend. Nothing reaches
edupage.org or any other server. Not covered there: a successful sign-in through the old `edubarLogin.php`
form (the fake only refuses on it), double puppeting outside Weft's mode, and arrival and meal notices turned on.

`E2E_MEASURE=5m` measures the bridge signed in and polling every 30 s against the fake: on a laptop it used
about 31 MB of memory and 0.4–0.9 s of CPU per hour. Weft's Python bridge used 33 MB and about 1.8 s per
hour polling the real EduPage every 5 minutes; the workloads differ, so take it only as "about the same
memory, less CPU".

## License

AGPL-3.0-or-later, like the mautrix bridges.
