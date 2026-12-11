package miniotest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func nameAndRun(t *testing.T) string {
	t.Helper()
	e, err := readEnv(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	return e.run
}

// TM-9: a new versioned bucket named with the run, the test's hash and a count.
func TestTM9_AskGetsNewVersionedBucket(t *testing.T) {
	_, srv := Start(t)
	want := bucketName(nameAndRun(t), t.Name(), countOf(t, srv.Bucket))
	if srv.Bucket != want {
		t.Fatalf("bucket %q, want %q", srv.Bucket, want)
	}
	if !strings.HasPrefix(srv.Bucket, "t-"+nameAndRun(t)+"-"+hash12(t.Name())+"-") {
		t.Fatalf("bucket %q not named from run and test hash", srv.Bucket)
	}
	e, _ := readEnv(os.Getenv)
	out, err := e.client().GetBucketVersioning(context.Background(), &s3.GetBucketVersioningInput{Bucket: aws.String(srv.Bucket)})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != types.BucketVersioningStatusEnabled {
		t.Fatalf("versioning %q, want Enabled", out.Status)
	}
	// Not removed by the test: still there after Cleanup is the runner's
	// business; here, a second ask is another bucket with its own keys.
	store2, srv2 := Start(t)
	if srv2.Bucket == srv.Bucket {
		t.Fatalf("second ask reused %q", srv.Bucket)
	}
	list, err := store2.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("new bucket not empty: %v", list)
	}
}

// TM-10: the same test asking again gets the count one higher.
func TestTM10_SameTestAgainCountsUp(t *testing.T) {
	_, a := Start(t)
	_, b := Start(t)
	run := nameAndRun(t)
	if n := countOf(t, a.Bucket); n < 1 || b.Bucket != bucketName(run, t.Name(), n+1) {
		t.Fatalf("buckets %q, %q: want the second count one above the first", a.Bucket, b.Bucket)
	}
}

// TM-11: two asks at once give two buckets, neither waiting on the other.
func TestTM11_ConcurrentAsksGiveDistinctBuckets(t *testing.T) {
	e := serverFor(t)
	const n = 8
	var wg sync.WaitGroup
	names := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			names[i], errs[i] = e.makeBucket(context.Background(), t.Name())
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for i := range names {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if seen[names[i]] {
			t.Fatalf("bucket %q handed out twice", names[i])
		}
		seen[names[i]] = true
	}
}

// TM-12: the address is set and nothing answers there.
func TestTM12_NothingAnswersFailsAtOnce(t *testing.T) {
	lookup := func(k string) string {
		if k == "ICBFS_GOTEST_MINIO_ENDPOINT" {
			return "http://127.0.0.1:1"
		}
		return ""
	}
	e, err := readEnv(lookup)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = e.answers(answerWithin)
	if err == nil || !strings.Contains(err.Error(), "does not answer") || !strings.Contains(err.Error(), "http://127.0.0.1:1") {
		t.Fatalf("err = %v, want the run's MinIO at the endpoint does not answer", err)
	}
	if time.Since(start) > answerWithin+time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

// TM-13: no address: one line naming the command.
func TestTM13_NoAddressNamesTheCommand(t *testing.T) {
	_, err := readEnv(func(string) string { return "" })
	if err == nil {
		t.Fatal("no error without an address")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") || !strings.Contains(msg, "just test -run") || !strings.Contains(msg, "test/minio/gotest.sh run go test") {
		t.Fatalf("message %q: want one line naming both commands", msg)
	}
}

// TM-14: an own server, named from the run's, with the run's labels and no published port.
func TestTM14_OwnServerIsNamedLabelledAndRemoved(t *testing.T) {
	run, _ := readEnv(os.Getenv)
	name := ownName(run.server, t.Name())
	var srv Server
	t.Run("own", func(t *testing.T) {
		// The name comes from the subtest's name, so look it up.
		name = ownName(run.server, t.Name())
		_, srv = OwnServer(t)
		if srv.Endpoint == run.endpoint {
			t.Fatalf("own server at the run's address %s", srv.Endpoint)
		}
		out, err := docker("inspect", "-f", `{{index .Config.Labels "icbfs.gotest.run"}} {{len .NetworkSettings.Ports}} {{range $p, $b := .NetworkSettings.Ports}}{{len $b}}{{end}}`, name)
		if err != nil {
			t.Fatalf("inspect %s: %v: %s", name, err, out)
		}
		f := strings.Fields(out)
		if len(f) < 2 || f[0] != run.run {
			t.Fatalf("inspect %q: run label want %s", out, run.run)
		}
		if len(f) > 2 && f[2] != "0" {
			t.Fatalf("a port is published: %q", out)
		}
	})
	if out, err := docker("inspect", name); err == nil {
		t.Fatalf("own server %s still there after its test: %s", name, out)
	}
}

// countOf is the trailing count of bucket, which must be named for this test.
func countOf(t *testing.T, bucket string) int {
	t.Helper()
	prefix := "t-" + nameAndRun(t) + "-" + hash12(t.Name()) + "-"
	var n int
	if !strings.HasPrefix(bucket, prefix) {
		t.Fatalf("bucket %q: want prefix %q", bucket, prefix)
	}
	if _, err := fmt.Sscanf(strings.TrimPrefix(bucket, prefix), "%d", &n); err != nil || n < 1 {
		t.Fatalf("bucket %q: no count", bucket)
	}
	return n
}
