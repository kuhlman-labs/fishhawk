"""Local, read-only Git evidence for check-adr (Python 3.8+).

select(script_root, explicit_dir_or_None, (history, base, inputs)_or_None)
returns None for isolation/export/absent ref, or a Snapshot with a full OID
.base. snapshot.at(oid) lists .paths relative to docs/adr and .read(path)
returns bytes. Catch HistoryError per affected pin (C-d4-history, 1) and
OSError for operational failures (FAILED, 2). The caller handles signals
without history, external inputs and the census even on empty candidates.

B is a local observation. If upstream mirroring fails, the isolated gate
may see local main. An established pair can be newer than B, or a branch
behind B may look like a deletion and fail even unrelated verification.
On disagreement report .base, the ID and both possibilities. Stop, check
current main externally and inspect omissions. Have the operator refresh
stale refs, integrate main or restore omissions and rerun. Coordinate
in-flight runs before #5272. Never advance B here or substitute HEAD.
"""

import hashlib
import os
from pathlib import Path
import re
import runpy
import stat
import subprocess


_MAIN = "refs/remotes/origin/main"


class HistoryError(ValueError):
    """A required proof object or relationship is absent or invalid."""


def _gate_pin(root):
    # Bound by actual pairs, even if the count exceeds Python's int limit.
    env = os.environ
    count = env.get("GIT_CONFIG_COUNT", "")
    fields = sum(k.startswith(("GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_")) for k in env)
    n, partial = divmod(fields, 2)
    if partial or count.lstrip("0") != str(n):
        return False
    for i in range(n):
        key = env.get("GIT_CONFIG_KEY_%d" % i)
        value = env.get("GIT_CONFIG_VALUE_%d" % i)
        if not key or value is None:
            return False
    # Both gate launchers append their allowance last. Never forward a
    # caller's pattern, reset, unrelated config or partial sequence.
    return (key == "safe.directory" and "*" not in str(root)
            and value == ("/work" if root == Path("/work") else "*"))


def _corrupt(oid, result):
    """Recognize a complete cat-file diagnosis for this batch of one.

    An inflate message alone identifies no object. A loose header failure
    can produce a normal batch miss. Fatal corruption may instead follow
    the batch header, before Git can write the body.
    """
    inflate = rb"(?:error: inflate: data stream error \([^\n]+\)\n)?"
    loose = rb"[^\n]+/" + oid[:2] + b"/" + oid[2:]
    if result.returncode == 0 and result.stdout == oid + b" missing\n":
        # Git names a broken delta only through this single-object miss.
        if result.stderr == (b"error: inflate: data stream error (incorrect data check)\n"
                             b"error: delta data unpack-initial failed\n"):
            return True
        reasons = (inflate + rb"error: unable to unpack %s header\n" % oid,
                   rb"error: object file %s is empty\n" % loose,
                   rb"error: header for %s too long, exceeds [0-9]+ bytes\n" % oid)
    elif result.returncode == 128 and re.fullmatch(
            rb"(?:%s [a-z]+ [0-9]+\n)?" % oid, result.stdout):
        reasons = (inflate + rb"fatal: packed object %s \(stored in [^\n]+\.pack\) is corrupt\n" % oid,
                   inflate + rb"(?:error: corrupt loose object '%s'\n)?" % oid
                   + rb"fatal: loose object %s \(stored in %s\) is corrupt\n" % (oid, loose))
    else:
        return False
    return any(re.fullmatch(reason, result.stderr) for reason in reasons)


class _Git:
    def __init__(self, root, implicit):
        self.root = root
        self.argv = ["git", "-C", str(root)]
        if implicit and _gate_pin(root):
            self.argv.extend(["-c", "safe.directory=" + str(root)])
        self.env = {
            "PATH": os.environ.get("PATH", os.defpath), "LC_ALL": "C",
            # Losing .git between commands must not select a containing repo.
            "GIT_CEILING_DIRECTORIES": str(root.parent),
            "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_SYSTEM": os.devnull,
            "GIT_CONFIG_GLOBAL": os.devnull, "GIT_TERMINAL_PROMPT": "0",
            "GIT_NO_REPLACE_OBJECTS": "1", "GIT_NO_LAZY_FETCH": "1",
            "GIT_ALLOW_PROTOCOL": "",
        }
        if self.run("rev-parse", "--show-toplevel") != os.fsencode(root) + b"\n":
            raise OSError("Git top level differs from %s" % root)
        fmt = self.run("rev-parse", "--show-object-format")
        if fmt not in (b"sha1\n", b"sha256\n"):
            raise OSError("unknown Git object format")
        self.algorithm = fmt[:-1].decode()
        self.width = hashlib.new(self.algorithm).digest_size * 2

    def run(self, *args, data=b""):
        argv, env = self.argv, self.env
        if args[0] == "merge-base":
            # Use the commits' parents. Git warns even for an empty graft file.
            env = dict(env, GIT_GRAFT_FILE=os.devnull)
            argv = argv + ["-c", "advice.graftFileDeprecated=false", "-c", "core.commitGraph=false"]
        try:
            result = subprocess.run(argv + list(args), env=env,
                                    input=data, capture_output=True, timeout=10)
        except subprocess.TimeoutExpired as exc:
            raise OSError("git %s timed out" % args[0]) from exc
        err = result.stderr
        if args[0] == "merge-base" and result.stdout:
            raise OSError("git merge-base (exit %d): unexpected output" % result.returncode)
        if result.returncode or err:
            if args[0] == "merge-base":
                if result.returncode == 1 and not err:
                    raise HistoryError("%s is not a proven ancestor of %s" % args[-2:])
                # A gap between two present endpoints needs independent
                # confirmation. "Could not read" alone does not prove absence.
                gap = re.fullmatch(rb"error: Could not read ([0-9a-f]{%d})\n"
                                   rb"(?:error: could not parse commit \1\n)?" % self.width, err)
                if gap:
                    self.object(gap[1].decode(), "commit")
            # Debian Git warns when lazy fetching is disabled. Older Git
            # may reach the transport denial. Require a real batch miss too.
            if (args[0] == "cat-file" and not result.returncode
                    and result.stdout == data.strip() + b" missing\n"
                    and (err == b"warning: lazy fetching disabled; some objects may not be available\n"
                         or re.fullmatch(rb"fatal: transport '[^']+' not allowed\n", err))):
                return result.stdout
            if args[0] == "cat-file" and _corrupt(data.strip(), result):
                raise HistoryError("unavailable Git object %s: %s" %
                                   (data.strip().decode(), os.fsdecode(err).strip()))
            raise OSError("git %s (exit %d): %s" %
                          (args[0], result.returncode, os.fsdecode(err).strip()))
        return result.stdout

    def _common(self):
        common = self.run("rev-parse", "--git-common-dir")
        if not re.fullmatch(rb"[^\n]+\n", common):
            raise OSError("invalid Git common directory")
        return self.root / os.fsdecode(common[:-1])

    def main(self):
        raw = self.run("for-each-ref", "--format=%(refname)%00%(symref)%00%(objectname)", _MAIN)
        if raw:
            match = re.fullmatch(_MAIN.encode() + rb"\0\0([a-f0-9]+)\n", raw)
            if not match or len(match[1]) != self.width:
                raise OSError("invalid or indirect ref " + _MAIN)
            return match[1].decode()
        # Git silently skips some broken refs, notably dangling symrefs.
        directory = self._common()
        try:
            (directory / _MAIN).lstat()
        except FileNotFoundError:
            pass
        else:
            raise OSError("unresolved loose ref " + _MAIN)
        try:
            fd = os.open(directory / "packed-refs", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        except FileNotFoundError:
            return None
        with os.fdopen(fd, "rb") as packed:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                raise OSError("invalid packed-refs")
            if any(_MAIN.encode() in line.split() for line in packed):
                raise OSError("unresolved packed ref " + _MAIN)
        return None

    def _check_object_access(self, oid):
        # Git can silently omit unreadable storage. Probe the primary store
        # only (not objects/info/alternates), without retrying the lookup.
        objects = self._common() / "objects"
        flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
        try:
            fd = os.open(objects / oid[:2] / oid[2:], flags)
        except FileNotFoundError:
            pass
        else:
            os.close(fd)
            raise OSError("git reported missing but loose object exists: " + oid)
        try:
            packs = os.scandir(objects / "pack")
        except FileNotFoundError:
            return
        with packs:
            for entry in packs:
                if entry.name.endswith((".pack", ".idx")):
                    fd = os.open(entry.path, flags)
                    os.close(fd)

    def object(self, oid, kind):
        if not re.fullmatch("[0-9a-f]{%d}" % self.width, oid):
            raise HistoryError("expected full lowercase %s OID: %r" % (kind, oid))
        # Batch reports missing separately from command failure. Rehash the
        # returned payload, since even well-formed loose objects can be swapped.
        raw = self.run("cat-file", "--batch", data=oid.encode() + b"\n")
        if raw == oid.encode() + b" missing\n":
            self._check_object_access(oid)
            raise HistoryError("missing %s %s" % (kind, oid))
        header, _, payload = raw.partition(b"\n")
        if not re.fullmatch(oid.encode() + rb" [a-z]+ [0-9]+", header) or not payload.endswith(b"\n"):
            raise OSError("invalid git cat-file response for " + oid)
        _, actual, size = header.split()
        body = payload[:-1]
        if size != str(len(body)).encode():
            raise OSError("invalid git cat-file size for " + oid)
        if actual != kind.encode():
            raise HistoryError("expected %s %s, got %s" % (kind, oid, actual.decode()))
        digest = hashlib.new(self.algorithm, actual + b" " + size + b"\0" + body)
        if digest.hexdigest() != oid:
            raise HistoryError("invalid %s identity %s" % (kind, oid))
        return body

    def tree(self, oid):
        # Compare the listing to the validated tree, including names with
        # tabs/newlines. Never use a filename as a Git revision or pathspec.
        raw = self.object(oid, "tree")
        listing = self.run("ls-tree", "-z", oid)
        entries = {}
        encoded = bytearray()
        for row in listing.split(b"\0")[:-1]:
            match = re.fullmatch(rb"([0-7]{6}) ([a-z]+) ([0-9a-f]{%d})\t([^/]+)" % self.width, row)
            if not match:
                raise OSError("invalid git ls-tree response for " + oid)
            mode, kind, child, name = match.groups()
            encoded.extend(mode.lstrip(b"0") + b" " + name + b"\0" + bytes.fromhex(child.decode()))
            path = os.fsdecode(name)
            if path in entries or path in (".", ".."):
                raise HistoryError("invalid tree entry %r in %s" % (path, oid))
            entries[path] = (mode, kind, child.decode())
        if (listing and not listing.endswith(b"\0")) or encoded != raw:
            raise OSError("git ls-tree listing differs from " + oid)
        return entries


class _Records:
    def __init__(self, git, tree):
        self._git = git
        self._blobs = {}
        self._cache = {}
        self._collect(tree)
        self.paths = tuple(sorted(self._blobs))

    def _collect(self, tree):
        for name in ("docs", "adr"):
            entry = self._git.tree(tree).get(name)
            if entry is None:
                return
            mode, kind, tree = entry
            if (mode, kind) != (b"040000", b"tree"):
                raise HistoryError("expected tree at " + name)
        pending = [("", tree)]
        while pending:
            prefix, tree = pending.pop()
            for name, (mode, kind, oid) in self._git.tree(tree).items():
                path = prefix + name
                if (mode, kind) == (b"040000", b"tree"):
                    pending.append((path + "/", oid))
                elif mode in (b"100644", b"100755") and kind == b"blob":
                    self._blobs[path] = oid
                else:
                    raise HistoryError("not a regular blob or tree: docs/adr/" + path)

    def read(self, path):
        path = os.fspath(path)
        if path not in self._blobs:
            raise HistoryError("absent committed path: " + path)
        oid = self._blobs[path]
        if oid not in self._cache:
            self._cache[oid] = self._git.object(oid, "blob")
        return self._cache[oid]


class Snapshot:
    def __init__(self, git, base):
        self._git = git
        self.base = base
        self._records = {}
        self.at(base)

    def at(self, oid):
        if oid not in self._records:
            commit = self._git.object(oid, "commit")
            tree = re.match(rb"tree ([0-9a-f]{%d})\n" % self._git.width, commit)
            if not tree:
                raise HistoryError("invalid commit tree in " + oid)
            if oid != self.base:
                self._git.run("merge-base", "--is-ancestor", oid, self.base)
            self._records[oid] = _Records(self._git, tree[1].decode())
        return self._records[oid]


def _overlaps_candidate(history, candidate):
    # Direct API callers have no borrowed candidate descriptor. For an
    # absent candidate only its existing ancestors can overlap HISTORY.
    inventory = runpy.run_path(str(Path(__file__).resolve().with_name("adr_inventory.py")))
    for path in (candidate, *candidate.parents):
        try:
            fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        except FileNotFoundError:
            continue
        try:
            if path == candidate:
                return inventory["overlaps"](history, fd)
            return inventory["_contains"](history, fd)
        finally:
            os.close(fd)
    raise OSError("cannot locate candidate directory")


def select(root, explicit_dir, proof, *, overlaps_candidate=None):
    """Select B once. No discovery from cwd, HEAD, index or the candidate."""
    if proof is None and explicit_dir is not None:
        return None
    if proof is not None:
        history, base, _ = proof
        repo = Path(history).resolve()
        try:
            fd = os.open(repo, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        except FileNotFoundError:
            raise HistoryError("no history checkout at %s" % repo) from None
        try:
            if overlaps_candidate is None:
                candidate = Path(explicit_dir if explicit_dir is not None else Path(root) / "docs/adr")
                overlap = _overlaps_candidate(fd, candidate.resolve())
            else:
                overlap = overlaps_candidate(fd)
        finally:
            os.close(fd)
        if overlap:
            raise HistoryError("HISTORY must be separate from the candidate")
    else:
        repo = Path(root).resolve()
    try:
        mode = (repo / ".git").lstat().st_mode
    except FileNotFoundError:
        if proof is not None:
            raise HistoryError("no history checkout at %s" % repo) from None
        return None
    if not (stat.S_ISDIR(mode) or stat.S_ISREG(mode)):
        raise OSError("invalid .git at %s" % repo)
    git = _Git(repo, proof is None)
    if proof is None:
        base = git.main()
        if base is None:
            return None
    return Snapshot(git, base)
