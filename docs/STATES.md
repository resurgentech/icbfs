# States of a directory's Go-test MinIO server

This is the state table of the MinIO server that `test/minio/gotest.sh` starts for the Go tests of one directory (a module's own: the directory a recipe runs in). Each row, TM-n, names a state, an event, what happens and the next state; each row has a test: TM-1 to TM-8 and TM-15 in `test/minio/gotest_test.sh` against the real Docker, TM-9 to TM-14 as Go tests of `internal/testutil/miniotest`, TM-16 as `test/minio/only-helper.sh` shown red and green in `gotest_test.sh`.

| Row | State | Event | What happens | Next |
|---|---|---|---|---|
| TM-1 | no server of this directory | a run starts | the lock is taken; a server is started with a new run id in its name, no published port, no volume; it answers on its bridge address; the address, the keys and the run id are in the command's environment | Up |
| TM-2 | a server of this directory from an earlier run, running or stopped, its lock free | a run starts | removed, then TM-1 | Up |
| TM-3 | a server of another directory whose lock is free | any run starts | removed. One whose lock is held is not touched | — |
| TM-4 | Up, its run holds the lock | a second run of the same directory starts | refused at once with one line naming the directory and the first run's id; the first is not disturbed | Up |
| TM-5 | Up | the run's command ends, passed or failed | the server (and any own server of the run) is removed; the lock is released; the run's exit status is the command's | none |
| TM-6 | Up | the run is interrupted (INT, TERM, HUP) | as TM-5 | none |
| TM-7 | Up | the run is killed, or the machine stops | the server is left and its lock is free: stale. The next run anywhere removes it (TM-2, TM-3); `list` shows it as not alive | stale |
| TM-8 | any | Docker is not there, the image is missing, or the server does not answer within the limit | refused before the command runs, with one line saying which; nothing is left running | none |
| TM-9 | Up, its address in the environment | a test asks for a store | a new versioned bucket named with the run id, the test's name's hash and a count; no other test's keys are in it; the test does not remove it | — |
| TM-10 | Up | the same test asks again | another bucket, the count one higher | — |
| TM-11 | Up | two tests of one process ask at once | two buckets; neither waits for the other | — |
| TM-12 | the address is in the environment and nothing answers there | a test asks for a store | the test fails at once, saying the run's MinIO does not answer. It starts nothing | — |
| TM-13 | no address in the environment | a test asks for a store | the test fails at once with one line naming the command to run it through. It starts nothing | — |
| TM-14 | Up | a test asks for its own server | a container named with the run's server's name and the test's hash, the run's labels, no published port; removed when the test ends | — |
| TM-15 | any | `list` | one line a test server on the machine: directory, run id, created, alive or stale | — |
| TM-16 | the source | a Go file outside the helper imports the container library | the module's `ci` fails, naming the file | — |
