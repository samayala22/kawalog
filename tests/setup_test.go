// Package tests runs the two programs as a user does: kawalogd against a local Postgres and the S4 test bucket, and
// kawalog against kawalogd, through a proxy that can break the transfers.
//
// The tests need the S4 key in build/s4.env of the kawa repository next to this one, and this container:
//
//	docker run -d --name kawalog_test -p 127.0.0.1:55432:5432 \
//	    -e POSTGRES_USER=kawa_test -e POSTGRES_PASSWORD=kawa_test -e POSTGRES_DB=kawa_test postgres:17
//	docker exec kawalog_test sh -c "apt-get update && apt-get install -y ca-certificates"
//
// The certificates are for the backup, which runs in the container. All objects are written under test/ and deleted at
// the end.
package tests

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
)

const container = "kawalog_test"
const database = "kawalog_test"

var programs string           // folder of the two programs
var address string            // of kawalogd
var serverEnv []string        // configuration of kawalogd
var tokens map[string]string  // by their rights: r, rw, rwd
var bucket *s3.Client         // direct access to S4
var bucketName, prefix string // where the objects of the tests are

func TestMain(m *testing.M) {
	code, err := runTests(m)
	if err != nil {
		fmt.Println(err)
		code = 1
	}
	os.Exit(code)
}

func runTests(m *testing.M) (int, error) {
	var err error
	programs, err = os.MkdirTemp("", "kawalog")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(programs)
	for _, name := range []string{"client", "server"} {
		text, err := exec.Command("go", "build", "-o", program(name), "../"+name).CombinedOutput()
		if err != nil {
			return 1, fmt.Errorf("%s", text)
		}
	}
	err = configure()
	if err != nil {
		return 1, err
	}
	err = createDatabase()
	if err != nil {
		return 1, err
	}
	server := exec.Command(program("server"), "serve")
	server.Env = serverEnv
	err = server.Start()
	if err != nil {
		return 1, err
	}
	defer server.Wait()
	defer server.Process.Kill()
	for range 50 {
		c, err := net.Dial("tcp", address)
		if err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	code := m.Run()
	left, err := emptyBucket()
	if err == nil && code == 0 && len(left) > 0 {
		err = fmt.Errorf("the programs left objects in S4: %v", left)
	}
	return code, err
}

func program(name string) string {
	return filepath.Join(programs, name+".exe")
}

// configure makes the environment of kawalogd, with the tokens that it gives, and the direct access to S4.
func configure() error {
	keys, err := os.ReadFile("../../kawa/build/s4.env")
	if err != nil {
		return err
	}
	s4 := map[string]string{}
	for _, line := range strings.Fields(strings.TrimPrefix(string(keys), "\ufeff")) {
		name, value, _ := strings.Cut(line, "=")
		s4[name] = value
	}
	bucketName = s4["S4_BUCKET"]
	prefix = "test/" + rand.Text()[:8] + "/"
	bucket = s3.New(s3.Options{
		Region:                     strings.Split(s4["S4_ENDPOINT"], ".")[1],
		BaseEndpoint:               aws.String(s4["S4_ENDPOINT"]),
		UsePathStyle:               true,
		Credentials:                credentials.NewStaticCredentialsProvider(s4["S4_ACCESS_KEY"], s4["S4_SECRET_KEY"], ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	l, err := net.Listen("tcp", "127.0.0.1:0") // a free port
	if err != nil {
		return err
	}
	address = l.Addr().String()
	l.Close()

	text, err := exec.Command(program("server"), "token").Output()
	if err != nil {
		return err
	}
	tokens = map[string]string{}
	for _, t := range regexp.MustCompile(`token (\w+): (\w+)`).FindAllStringSubmatch(string(text), -1) {
		tokens[t[1]] = t[2]
	}
	serverEnv = append(os.Environ(), regexp.MustCompile(`TOKEN_\w+=\w+`).FindAllString(string(text), -1)...)
	serverEnv = append(serverEnv, "PGHOST=127.0.0.1", "PGPORT=55432", "PGDATABASE="+database, "PGUSER=kawa_test",
		"PGPASSWORD=kawa_test", "S4_PREFIX="+prefix, "LISTEN="+address)
	for name, value := range s4 {
		serverEnv = append(serverEnv, name+"="+value)
	}
	return nil
}

func createDatabase() error {
	ctx := context.Background()
	c, err := pgx.Connect(ctx, "postgres://kawa_test:kawa_test@127.0.0.1:55432/kawa_test")
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	for _, command := range []string{"drop database if exists %s with (force)", "create database %s"} {
		_, err = c.Exec(ctx, fmt.Sprintf(command, database))
		if err != nil {
			return err
		}
	}
	init := exec.Command(program("server"), "init")
	init.Env = serverEnv
	text, err := init.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s", text)
	}
	return nil
}

// objects lists the keys of S4 that begin with the prefix of the tests and start.
func objects(start string) ([]string, error) {
	var keys []string
	pages := s3.NewListObjectsV2Paginator(bucket, &s3.ListObjectsV2Input{Bucket: &bucketName, Prefix: aws.String(prefix + start)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(context.Background())
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			keys = append(keys, *o.Key)
		}
	}
	return keys, nil
}

func object(t *testing.T, key string) []byte {
	t.Helper()
	o, err := bucket.GetObject(context.Background(), &s3.GetObjectInput{Bucket: &bucketName, Key: &key})
	check(t, err)
	defer o.Body.Close()
	content, err := io.ReadAll(o.Body)
	check(t, err)
	return content
}

// emptyBucket deletes the objects of the tests. It returns those that the tests should have deleted: all but the backups.
func emptyBucket() ([]string, error) {
	keys, err := objects("")
	var left []string
	for _, key := range keys {
		_, failure := bucket.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: &bucketName, Key: &key})
		if failure != nil {
			err = failure
		}
		if !strings.HasPrefix(key, prefix+"backups/") {
			left = append(left, key)
		}
	}
	return left, err
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// request sends a request to kawalogd without the client, for what the client never sends.
func request(t *testing.T, token, method, path string, body any) (int, []byte) {
	t.Helper()
	text, err := json.Marshal(body)
	check(t, err)
	r, err := http.NewRequest(method, "http://"+address+path, bytes.NewReader(text))
	check(t, err)
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	a, err := http.DefaultClient.Do(r)
	check(t, err)
	defer a.Body.Close()
	answer, err := io.ReadAll(a.Body)
	check(t, err)
	return a.StatusCode, answer
}

// client is a user of kawalog, with its own home, working folder and proxy.
type client struct {
	t      *testing.T
	folder string // working folder
	home   string
	proxy  *proxy
}

func newClient(t *testing.T) *client {
	c := client{t: t, folder: t.TempDir(), home: t.TempDir(), proxy: startProxy(t)}
	c.useToken("rwd")
	return &c
}

func (c *client) useToken(rights string) {
	c.t.Helper()
	path := filepath.Join(c.home, ".kawalog", "config.json")
	check(c.t, os.MkdirAll(filepath.Dir(path), 0o755))
	check(c.t, os.WriteFile(path, fmt.Appendf(nil, `{"server": "%s", "token": "%s"}`, c.proxy.url, tokens[rights]), 0o644))
}

// write makes a file below the working folder.
func (c *client) write(path, content string) {
	c.t.Helper()
	path = filepath.Join(c.folder, path)
	check(c.t, os.MkdirAll(filepath.Dir(path), 0o755))
	check(c.t, os.WriteFile(path, []byte(content), 0o644))
}

func (c *client) read(path string) string {
	c.t.Helper()
	content, err := os.ReadFile(filepath.Join(c.folder, path))
	check(c.t, err)
	return string(content)
}

func (c *client) command(args ...string) *exec.Cmd {
	command := exec.Command(program("client"), args...)
	command.Env = append(os.Environ(), "HOME="+c.home, "USERPROFILE="+c.home)
	command.Dir = c.folder
	return command
}

// run returns the output of a command that must succeed.
func (c *client) run(args ...string) string {
	c.t.Helper()
	text, err := c.command(args...).CombinedOutput()
	if err != nil {
		c.t.Fatalf("kawalog %v: %v\n%s", args, err, text)
	}
	return string(text)
}

// fail runs a command that must fail with this text, without showing a signed URL.
func (c *client) fail(want string, args ...string) {
	c.t.Helper()
	text, err := c.command(args...).CombinedOutput()
	if err == nil || !strings.Contains(string(text), want) || strings.Contains(string(text), "X-Amz") {
		c.t.Fatalf("kawalog %v: %v, expected %q\n%s", args, err, want, text)
	}
}

// output decodes the standard output of a command that gives JSON.
func output[T any](c *client, args ...string) T {
	c.t.Helper()
	var v T
	text, err := c.command(args...).Output()
	if err == nil {
		err = json.Unmarshal(text, &v)
	}
	if err != nil {
		c.t.Fatalf("kawalog %v: %v\n%s", args, err, text)
	}
	return v
}
