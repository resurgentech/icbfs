// Package miniotest gives a test a versioned bucket on the MinIO its run
// owns. The run is `test/minio/gotest.sh run <command>` (`just test` goes
// through it): it starts one MinIO with no published port and puts its
// address in the environment (ICBFS_GOTEST_MINIO_ENDPOINT and siblings,
// docs/STATES.md rows TM-9 to TM-14). A test never starts a server of its
// own, except by asking for OwnServer.
package miniotest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/objstore/s3store"
	"github.com/resurgentech/icbfs/internal/testutil"
)

// Server is how to reach the bucket Start made.
type Server struct {
	Endpoint, AccessKey, SecretKey, Bucket string
}

// runEnv is the run's server, as gotest.sh puts it in the environment.
type runEnv struct {
	endpoint, accessKey, secretKey, run, server string
}

// answerWithin bounds the check that the run's MinIO answers (TM-12).
const answerWithin = 5 * time.Second

// readEnv reads the run's server from lookup (os.Getenv in a test). With
// no address it says how to run the test (TM-13).
func readEnv(lookup func(string) string) (runEnv, error) {
	e := runEnv{
		endpoint:  lookup("ICBFS_GOTEST_MINIO_ENDPOINT"),
		accessKey: lookup("ICBFS_GOTEST_MINIO_ACCESS_KEY"),
		secretKey: lookup("ICBFS_GOTEST_MINIO_SECRET_KEY"),
		run:       lookup("ICBFS_GOTEST_RUN"),
		server:    lookup("ICBFS_GOTEST_SERVER"),
	}
	if e.endpoint == "" {
		return e, fmt.Errorf("no MinIO for this test: run it through the run's server: `just test -run <name>` in the module, or `test/minio/gotest.sh run go test ...`")
	}
	if e.accessKey == "" {
		e.accessKey = "minioadmin"
	}
	if e.secretKey == "" {
		e.secretKey = "minioadmin"
	}
	return e, nil
}

// answers fails if the run's MinIO does not answer within d (TM-12).
func (e runEnv) answers(d time.Duration) error {
	c := http.Client{Timeout: d}
	resp, err := c.Get(e.endpoint + "/minio/health/live")
	if err != nil {
		return fmt.Errorf("the run's MinIO at %s does not answer: %v", e.endpoint, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the run's MinIO at %s does not answer: health check says %s", e.endpoint, resp.Status)
	}
	return nil
}

func (e runEnv) client() *s3.Client {
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(e.endpoint),
		UsePathStyle: true,
		Credentials:  awscreds.NewStaticCredentialsProvider(e.accessKey, e.secretKey, ""),
	})
}

// hash12 and hash8 are leading hex of the sha256 of a test's name.
func hash12(name string) string { return hashOf(name)[:12] }
func hash8(name string) string  { return hashOf(name)[:8] }

func hashOf(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

var (
	countMu sync.Mutex
	counts  = map[string]int{}
)

// nextCount is the per-process count of asks for testName, from 1. It is
// the only thing concurrent asks share.
func nextCount(testName string) int {
	countMu.Lock()
	defer countMu.Unlock()
	counts[testName]++
	return counts[testName]
}

// bucketName is t-<run id>-<12 hex of the test name's hash>-<count>.
func bucketName(run, testName string, count int) string {
	return fmt.Sprintf("t-%s-%s-%d", run, hash12(testName), count)
}

// makeBucket makes a new versioned bucket for testName on the run's server.
// The count is per process, and one run can have several processes (the
// split test groups, or one test name in two packages): a name another
// process took is skipped to the next count, so a bucket is never shared.
func (e runEnv) makeBucket(ctx context.Context, testName string) (string, error) {
	client := e.client()
	var bucket string
	for {
		bucket = bucketName(e.run, testName, nextCount(testName))
		_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)})
		if err == nil {
			break
		}
		var taken *types.BucketAlreadyOwnedByYou
		if !errors.As(err, &taken) {
			return bucket, fmt.Errorf("create bucket %s: %w", bucket, err)
		}
	}
	if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
		Bucket:                  aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		return bucket, fmt.Errorf("enable versioning on %s: %w", bucket, err)
	}
	return bucket, nil
}

// serverFor is the run's server, or the test fails (TM-12, TM-13).
func serverFor(t *testing.T) runEnv {
	t.Helper()
	e, err := readEnv(os.Getenv)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if err := e.answers(answerWithin); err != nil {
		t.Fatalf("%v", err)
	}
	return e
}

// Store is a new versioned bucket on the run's MinIO, kept after t.
func Store(t *testing.T) objstore.Store {
	t.Helper()
	store, _ := Start(t)
	return store
}

// Start is Store, also saying how to reach it (TM-9, TM-10, TM-11).
func Start(t *testing.T) (objstore.Store, Server) {
	t.Helper()
	return startOn(t, serverFor(t))
}

func startOn(t *testing.T, e runEnv) (objstore.Store, Server) {
	t.Helper()
	var bucket string
	var err error
	// A first call just after the server comes up can be refused for a moment.
	// The limit is the old Start's minute, unchanged.
	testutil.RetryUntilReady(t, time.Minute, func() error {
		bucket, err = e.makeBucket(context.Background(), t.Name())
		return err
	})
	t.Logf("miniotest: bucket %s on %s", bucket, e.endpoint)
	return s3store.New(e.client(), bucket), Server{Endpoint: e.endpoint, AccessKey: e.accessKey, SecretKey: e.secretKey, Bucket: bucket}
}

// Buckets returns a function making a new, empty versioned bucket on the
// run's MinIO for each call: for a test of many cases, each on a store of
// its own.
func Buckets(t *testing.T) func(t *testing.T) objstore.Store {
	t.Helper()
	e := serverFor(t)
	return func(t *testing.T) objstore.Store {
		t.Helper()
		store, _ := startOn(t, e)
		return store
	}
}
