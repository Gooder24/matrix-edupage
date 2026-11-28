// weft-import moves the state of Weft's Python EduPage bridge into this bridge's database (see
// connector.ImportWeft). Run it with both bridges stopped:
//
//	weft-import -db bridge.db -state ~/matrix-spike/edupage/state -user @me:example.org
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"go.mau.fi/util/dbutil"
	_ "go.mau.fi/util/dbutil/litestream" // the sqlite3-fk-wal driver
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"

	"github.com/Gooder24/matrix-edupage/pkg/connector"
)

func main() {
	dbPath := flag.String("db", "", "the bridge's SQLite database (made if missing)")
	state := flag.String("state", "", "the Python bridge's STATE_DIR")
	user := flag.String("user", "", "the Matrix user the login belongs to")
	bridgeID := flag.String("bridge-id", "", "the bridgev2 bridge ID (mxmain leaves it empty)")
	flag.Parse()
	_, server, ok := strings.Cut(*user, ":")
	if *dbPath == "" || *state == "" || !ok {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*dbPath, *state, id.UserID(*user), server, networkid.BridgeID(*bridgeID)); err != nil {
		fmt.Fprintln(os.Stderr, "weft-import:", err)
		os.Exit(1)
	}
}

func run(path, state string, user id.UserID, server string, bridgeID networkid.BridgeID) error {
	ctx := context.Background()
	raw, err := dbutil.NewWithDialect("file:"+path+"?_txlock=immediate", "sqlite3-fk-wal")
	if err != nil {
		return err
	}
	defer raw.Close()
	db := database.New(bridgeID, (&connector.EduPageConnector{}).GetDBMetaTypes(), raw)
	if err = db.Upgrade(ctx); err != nil {
		return fmt.Errorf("prepare the database: %w", err)
	}
	count, err := connector.ImportWeft(ctx, db, connector.WeftImport{StateDir: state, User: user, Server: server})
	if err != nil {
		return err
	}
	fmt.Println("imported:", count)
	return nil
}
