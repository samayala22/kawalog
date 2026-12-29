// Files in S4: listing, signed URLs, deletion.
package main

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"kawalog/api"
)

// urlLife is how long the signed URLs last.
const urlLife = 24 * time.Hour

// deleteMax is the number of objects that one DeleteObjects request accepts.
const deleteMax = 1000

type storage struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
	prefix  string // put before all keys: empty in production, test/... in the tests
}

// object is an object in S4: a piece of a file.
type object struct {
	key    string // key without the prefix
	number int    // number of the piece, from 1; 0 for an object that is not a piece
	bytes  int64  // size of the whole file before compression, given by the name of the object
	stored int64  // size of the object
	md5    string // ETag, which is the MD5 of the object
}

var regionOfEndpoint = regexp.MustCompile(`s3\.([a-z0-9-]+)\.`)

func newStorage(endpoint, bucket, accessKey, secretKey, prefix string) (*storage, error) {
	region := regionOfEndpoint.FindStringSubmatch(endpoint)
	if region == nil {
		return nil, fmt.Errorf("S4_ENDPOINT must be like https://s3.<region>.<host>")
	}
	if bucket == "" || accessKey == "" || secretKey == "" {
		return nil, fmt.Errorf("S4_BUCKET, S4_ACCESS_KEY and S4_SECRET_KEY must be set")
	}
	client := s3.New(s3.Options{
		Region:       region[1],
		BaseEndpoint: &endpoint,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		// S4 does not support the checksum that the SDK adds by default.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	presign := s3.NewPresignClient(client, s3.WithPresignExpires(urlLife))
	return &storage{client: client, presign: presign, bucket: bucket, prefix: prefix}, nil
}

// signPut signs the upload of a new object. The signature includes If-None-Match: *, so S4 refuses to replace one.
func (s *storage) signPut(ctx context.Context, key string) (string, error) {
	r, err := s.presign.PresignPutObject(ctx,
		&s3.PutObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key), IfNoneMatch: aws.String("*")})
	if err != nil {
		return "", fmt.Errorf("signing an upload: %w", err)
	}
	return r.URL, nil
}

func (s *storage) signGet(ctx context.Context, key string) (string, error) {
	r, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key)})
	if err != nil {
		return "", fmt.Errorf("signing a download: %w", err)
	}
	return r.URL, nil
}

// put writes an object from the server itself, replacing an earlier one.
func (s *storage) put(ctx context.Context, key string, body io.ReadSeeker) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: aws.String(s.prefix + key), Body: body})
	if err != nil {
		return fmt.Errorf("writing %s in S4: %w", key, err)
	}
	return nil
}

// list returns the objects of the files of the directory dir (with its trailing /) whose path in dir begins with start,
// by the path of their file.
func (s *storage) list(ctx context.Context, dir, start string) (map[string][]object, error) {
	files := map[string][]object{}
	pages := s3.NewListObjectsV2Paginator(s.client,
		&s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: aws.String(s.prefix + dir + start)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing %s in S4: %w", dir+start, err)
		}
		for _, o := range page.Contents {
			key := strings.TrimPrefix(aws.ToString(o.Key), s.prefix)
			path, bytes, number := api.ParsePieceName(strings.TrimPrefix(key, dir))
			files[path] = append(files[path], object{
				key:    key,
				number: number,
				bytes:  bytes,
				stored: aws.ToInt64(o.Size),
				md5:    strings.Trim(aws.ToString(o.ETag), `"`),
			})
		}
	}
	return files, nil
}

// remove deletes objects returned by list.
func (s *storage) remove(ctx context.Context, objects []object) error {
	for len(objects) > 0 {
		n := min(len(objects), deleteMax)
		ids := make([]types.ObjectIdentifier, n)
		for i, o := range objects[:n] {
			ids[i].Key = aws.String(s.prefix + o.key)
		}
		r, err := s.client.DeleteObjects(ctx,
			&s3.DeleteObjectsInput{Bucket: &s.bucket, Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)}})
		if err != nil {
			return fmt.Errorf("deleting files in S4: %w", err)
		}
		if len(r.Errors) > 0 {
			return fmt.Errorf("S4 did not delete %d files, the first with %s", len(r.Errors), aws.ToString(r.Errors[0].Code))
		}
		objects = objects[n:]
	}
	return nil
}

// sameFile checks that the objects in S4 are pieces of a file of this size.
func sameFile(objects []object, bytes int64) bool {
	count := api.PieceCount(bytes)
	for _, o := range objects {
		if o.bytes != bytes || o.number < 1 || o.number > count {
			return false
		}
	}
	return true
}

// complete checks that S4 has all pieces of a file of this size.
func complete(objects []object, bytes int64) bool {
	return len(objects) == api.PieceCount(bytes) && sameFile(objects, bytes)
}

// uploadPlan lists the missing pieces of a file of the directory dir, with their URLs, and the present ones. The objects
// must have passed sameFile.
func (s *storage) uploadPlan(ctx context.Context, dir string, f api.File, objects []object) (api.UploadPlan, error) {
	plan := api.UploadPlan{Path: f.Path, Bytes: f.Bytes, Missing: []api.PieceURL{}}
	var err error
	plan.Present, err = s.downloads(ctx, objects)
	if err != nil {
		return plan, err
	}
	count := api.PieceCount(f.Bytes)
	present := make([]bool, count+1)
	for _, o := range objects {
		present[o.number] = true
	}
	for number := 1; number <= count; number++ {
		if present[number] {
			continue
		}
		url, err := s.signPut(ctx, dir+api.PieceName(f.Path, f.Bytes, number))
		if err != nil {
			return plan, err
		}
		plan.Missing = append(plan.Missing, api.PieceURL{Number: number, URL: url})
	}
	return plan, nil
}

// downloads signs the download of the pieces of a file that are in S4, in order.
func (s *storage) downloads(ctx context.Context, objects []object) ([]api.PieceDownload, error) {
	pieces := make([]api.PieceDownload, len(objects))
	for i, o := range objects {
		url, err := s.signGet(ctx, o.key)
		if err != nil {
			return nil, err
		}
		pieces[i] = api.PieceDownload{PieceURL: api.PieceURL{Number: o.number, URL: url}, StoredBytes: o.stored, MD5: o.md5}
	}
	return pieces, nil
}

// storedFile describes a file from its objects.
func storedFile(path string, objects []object) api.StoredFile {
	bytes := objects[0].bytes
	f := api.StoredFile{Path: path, Bytes: bytes, Missing: api.PieceCount(bytes) - len(objects)}
	for _, o := range objects {
		f.StoredBytes += o.stored
	}
	return f
}
