#!/usr/bin/env python3
"""Offline rehearsal only: supply a stopped, isolated copy, never a live store.

    session_snapshot.py snapshot COPY_DIR NEW_DB
    session_snapshot.py restore DB NEW_DIR

Requires POSIX and Python 3.11+ with SQLite serialize/deserialize. The snapshot
must fit in memory. No Go locks, WAL recovery, or SQLite sidecar files are used.
The empty .lock is process coordination, not session data. The checksum detects
damage, not malicious replacement of an entire archive.
"""
import argparse
from contextlib import closing, contextmanager
import hashlib
import io
import json
import os
from pathlib import Path
import re
import sqlite3
import stat


_DIR = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
_SCHEMA = (
    'CREATE TABLE archive (raw_index BLOB NOT NULL, sha256 BLOB NOT NULL) STRICT',
    'CREATE TABLE sessions (position INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, '
    'message_count INTEGER NOT NULL, revision INTEGER NOT NULL, wal BLOB, sysprompt BLOB) STRICT',
    'CREATE TABLE messages (session_id TEXT NOT NULL REFERENCES sessions(id), '
    'seq INTEGER NOT NULL, raw BLOB NOT NULL, PRIMARY KEY(session_id, seq)) STRICT',
)


def _path(value):
    if not os.fspath(value) or '..' in Path(value).parts:
        raise ValueError('explicit path without traversal required')
    path = Path(value).absolute()
    # Refuse even explicit paths into the default Go layout, without querying
    # HOME, XDG, or the filesystem for any live session directory.
    if not path.name or re.search(r'/lyon-business/(?:runtime/)?sessions(?:/|$)', str(path)):
        raise ValueError('use an isolated copy outside the Lyon Business sessions layout')
    return path


@contextmanager
def _directory(path):
    # Pin each component; never resolve a symlink and then reopen its target.
    fd = os.open('/', _DIR)
    try:
        for part in path.parts[1:]:
            child = os.open(part, _DIR, dir_fd=fd)
            os.close(fd)
            fd = child
        yield fd
    finally:
        os.close(fd)


def _read(directory, name):
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    fd = os.open(name, flags, dir_fd=directory)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise ValueError('expected an unlinked regular copy: ' + name)
        with os.fdopen(fd, 'rb', closefd=False) as stream:
            return stream.read()
    finally:
        os.close(fd)


def _create(directory, name, data):
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW
    fd = os.open(name, flags, 0o600, dir_fd=directory)
    try:
        with os.fdopen(fd, 'wb') as stream:
            os.fchmod(fd, 0o600)
            stream.write(data)
            stream.flush()
            os.fsync(fd)
    except BaseException:
        os.unlink(name, dir_fd=directory)
        raise


def _object(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError('duplicate JSON key')
    return result


def _invalid_number(_):
    raise ValueError('invalid JSON number')


def _json(raw):
    return json.loads(raw.decode('utf-8'), object_pairs_hook=_object, parse_constant=_invalid_number)


def _index(raw):
    entries = _json(raw)
    if not isinstance(entries, list):
        raise ValueError('index.json must be an array')
    sessions = []
    names = {'index.json'}
    for pos, entry in enumerate(entries):
        if not isinstance(entry, dict):
            raise ValueError('invalid index entry')
        sid = entry.get('id')
        if (not isinstance(sid, str) or not re.fullmatch(r'[A-Za-z0-9_-][A-Za-z0-9_.-]*', sid)
                or '..' in sid or sid.endswith('.wal')):
            raise ValueError('unsafe or ambiguous session id')
        count, revision = entry.get('message_count'), entry.get('revision', 0)
        if any(type(n) is not int or not 0 <= n < 2**63 for n in (count, revision)):
            raise ValueError('invalid message_count or revision')
        if sid + '.jsonl' in names:
            raise ValueError('duplicate session id')
        names.update(sid + suffix for suffix in ('.jsonl', '.wal.jsonl', '.sysprompt'))
        sessions.append((pos, sid, count, revision))
    return sessions, names


def _lines(raw, *, wal=False):
    lines = io.BytesIO(raw).readlines()  # Preserve CRLF and unterminated last records.
    calls = set()
    for line in lines:
        obj = _json(line)
        if not isinstance(obj, dict):
            raise ValueError('JSONL record must be an object')
        if wal:
            call = obj.get('tool_call_id')
            if not isinstance(call, str) or not call.strip() or call in calls:
                raise ValueError('missing or duplicate WAL tool_call_id')
            calls.add(call)
    return lines


def _digest(files):
    digest = hashlib.sha256()
    for name, raw in sorted(files.items()):
        digest.update(name.encode('ascii') + b'\0')
        digest.update(len(raw).to_bytes(8, 'big'))
        digest.update(raw)
    return digest.digest()


def _pack(directory):
    present = set(os.listdir(directory))
    if 'index.json' not in present:
        raise ValueError('missing index.json')
    raw = _read(directory, 'index.json')
    sessions, allowed = _index(raw)
    if present - allowed - {'.lock'}:
        raise ValueError('unknown file or orphan session data')
    if '.lock' in present and _read(directory, '.lock'):
        raise ValueError('nonempty .lock')
    files = {'index.json': raw}
    with closing(sqlite3.connect(':memory:')) as db:
        db.execute('PRAGMA foreign_keys=ON')
        for statement in _SCHEMA:
            db.execute(statement)
        for meta in sessions:
            _, sid, count, _ = meta
            transcript = sid + '.jsonl'
            if transcript not in present:
                raise ValueError('missing ' + transcript)
            for name in (transcript, sid + '.wal.jsonl', sid + '.sysprompt'):
                if name in present:
                    files[name] = _read(directory, name)
            lines = _lines(files[transcript])
            if len(lines) != count:
                raise ValueError('message_count mismatch for ' + sid)
            wal = files.get(sid + '.wal.jsonl')
            if wal is not None:
                _lines(wal, wal=True)
            db.execute('INSERT INTO sessions VALUES (?,?,?,?,?,?)',
                       (*meta, wal, files.get(sid + '.sysprompt')))
            db.executemany('INSERT INTO messages VALUES (?,?,?)',
                           ((sid, seq, line) for seq, line in enumerate(lines)))
        db.execute('INSERT INTO archive VALUES (?,?)', (raw, _digest(files)))
        db.commit()
        return db.serialize()


def _unpack(image):
    if not image.startswith(b'SQLite format 3\0') or image[18:20] != b'\x01\x01':
        raise ValueError('not a standalone session snapshot')
    with closing(sqlite3.connect(':memory:')) as db:
        db.deserialize(image)
        db.execute('PRAGMA trusted_schema=OFF')
        db.execute('PRAGMA temp_store=MEMORY')
        db.execute('PRAGMA query_only=ON')
        schema = tuple(row[0] for row in db.execute(
            'SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY rowid'))
        if schema != _SCHEMA:
            raise ValueError('unknown snapshot schema')
        if (db.execute('PRAGMA integrity_check').fetchall() != [('ok',)]
                or db.execute('PRAGMA foreign_key_check').fetchone() is not None):
            raise ValueError('SQLite integrity check failed')
        [(raw, checksum)] = db.execute('SELECT raw_index, sha256 FROM archive')
        sessions, _ = _index(raw)
        files = {'index.json': raw}
        rows = db.execute('SELECT * FROM sessions ORDER BY position')
        for meta, row in zip(sessions, rows, strict=True):
            if row[:4] != meta:
                raise ValueError('session metadata differs from index')
            _, sid, count, _, wal, prompt = row
            records = db.execute('SELECT seq, raw FROM messages WHERE session_id=? ORDER BY seq', (sid,))
            lines = []
            for seq, line in records:
                if seq != len(lines):
                    raise ValueError('invalid message sequence')
                lines.append(line)
            transcript = b''.join(lines)
            if len(lines) != count or _lines(transcript) != lines:
                raise ValueError('message_count or record boundary mismatch')
            files[sid + '.jsonl'] = transcript
            if wal is not None:
                _lines(wal, wal=True)
                files[sid + '.wal.jsonl'] = wal
            if prompt is not None:
                files[sid + '.sysprompt'] = prompt
        if _digest(files) != checksum:
            raise ValueError('snapshot checksum mismatch')
        return files


def snapshot(source, database):
    source, database = _path(source), _path(database)
    if source in database.parents:
        raise ValueError('database must be outside the source copy')
    with _directory(source) as directory:
        image = _pack(directory)
    _unpack(image)  # Check the serialized database before creating any output.
    with _directory(database.parent) as parent:
        _create(parent, database.name, image)


def restore(database, destination):
    database, destination = _path(database), _path(destination)
    with _directory(database.parent) as parent:
        files = _unpack(_read(parent, database.name))
    with _directory(destination.parent) as parent:
        os.mkdir(destination.name, 0o700, dir_fd=parent)
        try:
            directory = os.open(destination.name, _DIR, dir_fd=parent)
            written = []
            try:
                os.fchmod(directory, 0o700)
                for name, raw in files.items():
                    _create(directory, name, raw)
                    written.append(name)
            except BaseException:
                for name in written:
                    os.unlink(name, dir_fd=directory)
                raise
            finally:
                os.close(directory)
        except BaseException:
            os.rmdir(destination.name, dir_fd=parent)
            raise


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    actions = parser.add_subparsers(required=True)
    for action in (snapshot, restore):
        command = actions.add_parser(action.__name__)
        command.add_argument('source')
        command.add_argument('destination')
        command.set_defaults(action=action)
    args = parser.parse_args()
    try:
        args.action(args.source, args.destination)
    except (ValueError, OSError, sqlite3.Error, RecursionError) as exc:
        parser.error(str(exc))


if __name__ == '__main__':
    main()
