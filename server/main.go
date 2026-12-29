// kawalogd is the server of the catalog of grids and cases: rows in Postgres, files in S4.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/alecthomas/kong"
)

const description = `Server of kawalog, the catalog of grids and cases.

These environment variables give the configuration:

  PGHOST, PGPORT, PGDATABASE, PGUSER, PGPASSWORD, PGSSLMODE   the database
  S4_ENDPOINT, S4_BUCKET, S4_ACCESS_KEY, S4_SECRET_KEY        the bucket
  S4_PREFIX           text before all keys, only for tests
  TOKEN_R_SHA256      hash of the token that can read
  TOKEN_RW_SHA256     hash of the token that can read and write
  TOKEN_RWD_SHA256    hash of the token that can read, write and delete
  LISTEN              address of the server, 127.0.0.1:8090 by default`

type commands struct {
	Serve  serveCommand  `cmd:"" help:"Start the server."`
	Init   initCommand   `cmd:"" help:"Make the tables in an empty database."`
	Token  tokenCommand  `cmd:"" help:"Show three new tokens and their hashes. The server does not keep the tokens."`
	Backup backupCommand `cmd:"" help:"Write a copy of the database to backups/ in the bucket. This command uses pg_dump."`
}

type serveCommand struct{}
type initCommand struct{}
type tokenCommand struct{}
type backupCommand struct{}

func main() {
	log.SetFlags(0) // systemd adds the time
	var c commands
	k := kong.Parse(&c, kong.Name("kawalogd"), kong.Description(description))
	k.FatalIfErrorf(k.Run())
}

// allRights are the rights of the three tokens.
var allRights = []string{"r", "rw", "rwd"}

func hashVariable(rights string) string {
	return "TOKEN_" + strings.ToUpper(rights) + "_SHA256"
}

func tokensFromEnvironment() ([]token, error) {
	var tokens []token
	for _, rights := range allRights {
		hash, err := hex.DecodeString(os.Getenv(hashVariable(rights)))
		if err != nil || len(hash) != sha256.Size {
			return nil, fmt.Errorf("%s must be 64 hexadecimal digits: run kawalogd token", hashVariable(rights))
		}
		tokens = append(tokens, token{rights: rights, hash: [sha256.Size]byte(hash)})
	}
	return tokens, nil
}

func storageFromEnvironment() (*storage, error) {
	return newStorage(os.Getenv("S4_ENDPOINT"), os.Getenv("S4_BUCKET"), os.Getenv("S4_ACCESS_KEY"),
		os.Getenv("S4_SECRET_KEY"), os.Getenv("S4_PREFIX"))
}

func (*serveCommand) Run() error {
	tokens, err := tokensFromEnvironment()
	if err != nil {
		return err
	}
	s4, err := storageFromEnvironment()
	if err != nil {
		return err
	}
	db, err := openDatabase(context.Background())
	if err != nil {
		return err
	}
	address := os.Getenv("LISTEN")
	if address == "" {
		address = "127.0.0.1:8090"
	}
	h := http.Server{
		Addr:              address,
		Handler:           newHandler(&server{db: db, s4: s4, tokens: tokens}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // deleting a large case takes many requests to S4
		IdleTimeout:       2 * time.Minute,
	}
	log.Printf("listening on %s", address)
	return h.ListenAndServe()
}

func (*initCommand) Run() error {
	ctx := context.Background()
	db, err := openDatabase(ctx)
	if err != nil {
		return err
	}
	return db.createTables(ctx)
}

func (*tokenCommand) Run() error {
	for _, rights := range allRights {
		b := make([]byte, 32)
		rand.Read(b)
		text := hex.EncodeToString(b)
		fmt.Printf("token %s: %s\n%s=%x\n\n", rights, text, hashVariable(rights), sha256.Sum256([]byte(text)))
	}
	return nil
}

// Run writes the dump to a temporary file first, so that a failure of pg_dump leaves nothing in S4. Restore it with
// pg_restore.
func (*backupCommand) Run() error {
	s4, err := storageFromEnvironment()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "kawalog-*.dump")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	dump := exec.Command("pg_dump", "--format=custom", "--file="+f.Name())
	dump.Stderr = os.Stderr
	err = dump.Run()
	if err != nil {
		return fmt.Errorf("pg_dump: %w", err)
	}
	key := "backups/" + time.Now().UTC().Format("2006-01-02T150405Z") + ".dump"
	err = s4.put(context.Background(), key, f)
	if err != nil {
		return err
	}
	log.Printf("wrote %s", key)
	return nil
}
