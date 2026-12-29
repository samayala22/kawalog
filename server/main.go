// kawalogd is the server of the catalog of grids and runs: rows in Postgres, files in S4.
//
//	kawalogd serve    answer the requests
//	kawalogd init     create the tables
//	kawalogd token    print a new token and the TOKEN_SHA256 of the server
//	kawalogd backup   write a dump of the database in backups/ of the bucket
//
// Its configuration is in environment variables:
//
//	PGHOST, PGPORT, PGDATABASE, PGUSER, PGPASSWORD, PGSSLMODE   the database
//	S4_ENDPOINT, S4_BUCKET, S4_ACCESS_KEY, S4_SECRET_KEY        the bucket
//	S4_PREFIX      put before all keys, for tests
//	TOKEN_SHA256   SHA-256 of the token, in hexadecimal
//	LISTEN         address of the server, 127.0.0.1:8090 by default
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
	"time"
)

func main() {
	log.SetFlags(0) // systemd adds the time
	if len(os.Args) != 2 {
		log.Fatal("usage: kawalogd serve | init | token | backup")
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve()
	case "init":
		err = initialize()
	case "token":
		printToken()
	case "backup":
		err = backup()
	default:
		err = fmt.Errorf("unknown command %s", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func storageFromEnvironment() (*storage, error) {
	return newStorage(os.Getenv("S4_ENDPOINT"), os.Getenv("S4_BUCKET"), os.Getenv("S4_ACCESS_KEY"),
		os.Getenv("S4_SECRET_KEY"), os.Getenv("S4_PREFIX"))
}

func serve() error {
	hash, err := hex.DecodeString(os.Getenv("TOKEN_SHA256"))
	if err != nil || len(hash) != sha256.Size {
		return fmt.Errorf("TOKEN_SHA256 must be 64 hexadecimal digits: run kawalogd token")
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
		Handler:           newHandler(&server{db: db, s4: s4, tokenHash: [sha256.Size]byte(hash)}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // deleting a large run takes many requests to S4
		IdleTimeout:       2 * time.Minute,
	}
	log.Printf("listening on %s", address)
	return h.ListenAndServe()
}

func initialize() error {
	ctx := context.Background()
	db, err := openDatabase(ctx)
	if err != nil {
		return err
	}
	return db.createTables(ctx)
}

func printToken() {
	b := make([]byte, 32)
	rand.Read(b)
	token := hex.EncodeToString(b)
	hash := sha256.Sum256([]byte(token))
	fmt.Printf("token         %s\nTOKEN_SHA256  %x\n", token, hash)
}

// backup writes the dump to a temporary file first, so that a failure of pg_dump leaves nothing in S4. Restore it with
// pg_restore.
func backup() error {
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
