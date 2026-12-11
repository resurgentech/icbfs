package miniosrc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
)

// TestMinIOSourceReceivesRealNotification: against the run's MinIO, a
// real write produces a real notification.
func TestMinIOSourceReceivesRealNotification(t *testing.T) {
	ctx := context.Background()

	_, srv := miniotest.Start(t)
	client, err := minio.New(strings.TrimPrefix(srv.Endpoint, "http://"), &minio.Options{
		Creds:  credentials.NewStaticV4(srv.AccessKey, srv.SecretKey, ""),
		Secure: false,
	})
	if err != nil {
		t.Fatalf("new minio client: %v", err)
	}
	bucket := srv.Bucket
	const prefix = "0000-"
	src := New(ctx, client, bucket, prefix)
	t.Cleanup(func() { src.Close() })

	// The API says nothing when its long poll is established, so give it a
	// moment before writing.
	time.Sleep(500 * time.Millisecond)

	// A key under prefix should be delivered (matches the server-side
	// filter); a key outside it, written at the same time, should not.
	const matchingKey = prefix + "some-uuid"
	const nonMatchingKey = "9999-some-other-uuid"
	if _, err := client.PutObject(ctx, bucket, matchingKey, strings.NewReader("v1"), 2, minio.PutObjectOptions{}); err != nil {
		t.Fatalf("put matching object: %v", err)
	}
	if _, err := client.PutObject(ctx, bucket, nonMatchingKey, strings.NewReader("v1"), 2, minio.PutObjectOptions{}); err != nil {
		t.Fatalf("put non-matching object: %v", err)
	}

	select {
	case sig := <-src.Signals():
		if sig.Key != matchingKey {
			t.Fatalf("got signal for key %q, want %q (the prefix-scoped match)", sig.Key, matchingKey)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for a real MinIO bucket notification")
	}

	// The non-matching key must never arrive — confirms the server-side
	// prefix filter, not just that signals arrive at all.
	select {
	case sig := <-src.Signals():
		t.Fatalf("received an unexpected second signal for key %q — prefix filtering isn't working", sig.Key)
	case <-time.After(2 * time.Second):
		// Expected: nothing else should arrive.
	}
}
