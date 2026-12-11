package miniotest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/testutil/minioimage"
)

// OwnServer starts a MinIO for this test alone (TM-14): a container named
// <the run's server>-<8 hex of the test name's hash>, with the run's labels,
// no published port, removed when the test ends (and with the run, by its
// labels). It returns a store on a bucket of it.
func OwnServer(t *testing.T) (objstore.Store, Server) {
	t.Helper()
	run := serverFor(t)
	name := ownName(run.server, t.Name())
	labels, err := serverLabels(run.server)
	if err != nil {
		t.Fatalf("own server: %v", err)
	}
	args := []string{"run", "-d", "--name", name}
	for _, k := range []string{"icbfs.gotest.dir", "icbfs.gotest.run"} {
		args = append(args, "--label", k+"="+labels[k])
	}
	args = append(args, "-e", "MINIO_ROOT_USER="+run.accessKey, "-e", "MINIO_ROOT_PASSWORD="+run.secretKey,
		minioimage.Image(), "server", "/data", "--address", ":9000")
	if out, err := docker(args...); err != nil {
		t.Fatalf("own server: docker run: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := docker("rm", "-f", "-v", name); err != nil {
			t.Logf("remove own server %s: %v: %s", name, err, out)
		}
	})
	ip, err := docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
	if err != nil || strings.TrimSpace(ip) == "" {
		t.Fatalf("own server %s: no address: %v: %s", name, err, ip)
	}
	own := run
	own.endpoint = "http://" + strings.TrimSpace(ip) + ":9000"
	deadline := time.Now().Add(60 * time.Second)
	for own.answers(2*time.Second) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("own server %s does not answer at %s", name, own.endpoint)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return startOn(t, own)
}

func ownName(server, testName string) string {
	return server + "-" + hash8(testName)
}

// serverLabels reads the run's two labels from its server container.
func serverLabels(server string) (map[string]string, error) {
	out, err := docker("inspect", "-f",
		`{{index .Config.Labels "icbfs.gotest.dir"}}{{"\n"}}{{index .Config.Labels "icbfs.gotest.run"}}`, server)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %v: %s", server, err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		return nil, fmt.Errorf("inspect %s: unexpected labels %q", server, out)
	}
	return map[string]string{"icbfs.gotest.dir": lines[0], "icbfs.gotest.run": lines[1]}, nil
}

func docker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.Env = os.Environ()
	err := cmd.Run()
	return buf.String(), err
}
