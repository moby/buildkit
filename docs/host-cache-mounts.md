# Host cache mounts

Cache mounts (`RUN --mount=type=cache` in a Dockerfile, `llb.AsPersistentCacheDir`
in LLB) normally live in the snapshotter. Their contents go away with the
snapshotter's records, for example when the cache is pruned or the builder is
recreated, and they can't be shared between BuildKit daemons.

A cache mount ID can instead be made host-backed: `buildkitd` then keeps its
contents in a plain directory on the host, which can sit on a persistent disk
or on a filesystem shared by several daemons.

## Managing host-backed IDs

```console
$ buildctl cache-mount create gocache
$ buildctl cache-mount ls --size
ID       INSTANCES  SIZE
gocache  1          1.20GiB
$ buildctl cache-mount reset gocache
$ buildctl cache-mount rm gocache
```

Once an ID is host-backed, every build on the daemon that mounts it uses the
host directory:

```dockerfile
RUN --mount=type=cache,id=gocache,target=/root/.cache/go-build go build ./...
```

- `create` makes the ID host-backed. Builds don't change, and clients only ever
  name the ID: where the directory is stays a daemon detail.
- `ls` lists host-backed IDs. `--size` also shows disk usage, which reads every
  file of every cache.
- `reset` empties the cache, as `--no-cache` does.
- `rm` deletes the ID and its contents; later builds use a regular cache mount
  for it. It fails while a build is using the cache.

The same operations are available as `ListCacheMounts`, `CreateCacheMount`,
`RemoveCacheMount` and `ResetCacheMount` in the control API and the Go client.

The Dockerfile frontend prefixes cache mount IDs with `BUILDKIT_CACHE_MOUNT_NS`.
When it's unset, `create gocache` matches `id=gocache`; when it's set to `ns`,
use `create ns/gocache`. A cache mount without an `id` uses its target path as
the ID, so `target=/root/.cache` matches `create /root/.cache`, or
`ns/root/.cache` with a namespace. IDs are compared as paths: leading and
repeated slashes are ignored, so `/gocache` and `gocache` are the same ID.

## Where the caches live

Host-backed caches live in the `cache-mounts` directory of the BuildKit root
(`/var/lib/buildkit/cache-mounts` by default), one subdirectory per ID. An ID is
host-backed exactly when its subdirectory exists. To keep caches when the rest
of the BuildKit state is thrown away, or to share them between daemons, put
that directory on its own volume.

`buildkitd` creates the directory when it doesn't exist. It doesn't use it, and
the API reports why, if it is not owned by the user `buildkitd` runs as or is
accessible by group or others: build output lands there as-is, including
setuid binaries and device nodes that builds create. Every parent directory
must also be owned by root or by that user, and writable only by its owner
unless it has the sticky bit, as `/tmp` does; otherwise someone else could
replace the directory while `buildkitd` runs.

Each ID's subdirectory holds numbered instances, each with a lock file:

```text
/var/lib/buildkit/cache-mounts/gocache/
├── 0/              # cache contents mounted into builds
├── 0.lock
├── 0.retired       # only while a reset is pending for an instance in use
├── 0.retired.lock
├── 1/              # only created when instance 0 was busy, see sharing modes
├── 1.lock
├── .create.lock    # serializes creating instances
└── base-1000-1000-0750-<hash>/   # the same layout, for mounts with uid/gid/mode
```

To seed a cache, create the ID, then populate `0/` while no build uses it.

## Sharing modes and multiple daemons

Daemons coordinate through `flock(2)` locks on the `*.lock` files, so the
sharing modes apply across every daemon that sees the same directory:

| Mode               | Behavior                                                                                                  |
|--------------------|-----------------------------------------------------------------------------------------------------------|
| `sharing=shared`   | Any number of builds use instance `0` at the same time. If a `locked` or `private` build holds it, a different instance is used. |
| `sharing=locked`   | One build at a time per instance. Other `locked` builds wait.                                             |
| `sharing=private`  | One build at a time per instance. Other `private` builds use, or create, another instance instead of waiting. |

When the directory is on a network filesystem, the filesystem must support
`flock(2)` across clients, such as NFSv4, and preserve ownership: a rootful
`buildkitd` on an NFS export with `root_squash` can't use it. All daemons that
share the directory must run as the same user with the same user namespace
mapping, and an ID created through one of them is host-backed on all of them.

## Cache mounts with `uid`, `gid` or `mode`

A Dockerfile cache mount with `uid`, `gid` or `mode` starts from a directory
with that ownership and mode. Each base gets its own set of instances in a
`base-*` subdirectory, so mounts of one ID with different options are separate
caches, as with snapshot cache mounts. For `RUN` steps a base is identified by
the build step that produces it, which is the same on every daemon; containers
that frontends start directly are identified only by the selected directory's
ownership and mode.

A cache mount that starts from a populated directory, `from=<stage or image>`
with `source=`, is rejected when its ID is host-backed.

## Interaction with cache management

- `--no-cache`, and other ways of ignoring the cache of a step that has the
  cache mount, reset the ID, including its `base-*` subdirectories. An instance
  that another build is using at that moment keeps its files until that build
  finishes, but is retired: no later build uses it, so the build that asked for
  the reset starts empty.
- `buildctl du` doesn't report host-backed caches, and `buildctl prune` and
  garbage collection don't remove them. Use `buildctl cache-mount ls --size`,
  `reset` and `rm` instead.

Host cache mounts aren't supported on Windows.
