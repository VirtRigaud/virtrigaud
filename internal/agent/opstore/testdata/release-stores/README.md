# Operation stores written by released agents

Each directory holds operation stores that the code of one release wrote.
`release_store_test.go` opens copies of them with the current code, so that a
change that would make an upgraded agent misread its host's store fails in CI.

All of the content is made up by the test: random identifiers, names such as
`host-1` and `vm-kept`, no key, credential, host name or data of a real host.

**Never regenerate or edit a release's files to make a test pass.** Hosts hold
stores like these. Fix the code instead.

| Store | Content |
|---|---|
| `base` | No fencing, storage or VM scope records (journal schema 2). An earlier enrolment is frozen, with an operation that never ran. |
| `full` | A fencing-mode enrolment and storage and VM scope records (journal schema 5), and an operation ended by an approved release. |
| `quarantined` | The same records as `full`, but no interrupted step, and quarantined by an approved request. |

Between them, `base` and `full` hold operations in every state, some of them
compacted to tombstones. Both were copied while steps of every class were
running, one of them the second step of a Delete whose first was done, as a
power cut would leave them.

In each store:

- `state/` has the files as they lie in the agent's state directory.
- `expected.json` says what the release itself read from them: the store's
  position and schema and the state of every operation. For `base` and `full`
  it also has the SHA-256 of every record outside the journal's own buckets,
  and what the release made of the running steps after a restart, both when
  they had had their effect and when they had not.

The storage part of `full` is one record of each kind (pool, binding, cache
entry, project, operation, agent-internal operation, tombstone). They are read
back; no storage work is resumed from them.

## Which code wrote them

`v0.5.0-beta.1` was written by the code of the tag `v0.5.0-beta.1`, with
`release_store_write_test.go` and `release_store_scope_dev_test.go` copied into
its `internal/agent/opstore`; these tests did not exist yet.

## Adding a release

From the root of a clean checkout of the release's tag:

```bash
VRTG_WRITE_RELEASE_STORES="$PWD/internal/agent/opstore/testdata/release-stores/$(git describe --exact-match --tags --match 'v*')" go test -tags virtrigaud_dev -count=1 -run '^TestWriteReleaseStores$' ./internal/agent/opstore
```

Commit the new directory to `main`. Existing directories are never written
again: the writer refuses one that is there.
