import json
import sqlite3
import stat
import tempfile
import unittest
from contextlib import closing
from pathlib import Path

if __package__:
    from .session_snapshot import restore, snapshot
else:
    from session_snapshot import restore, snapshot


class SessionSnapshotTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name).resolve()
        self.src, self.db, self.out = root / 'copy', root / 'archive.db', root / 'new'
        self.src.mkdir()
        self.files = {
            'index.json': b'[ {"id":"z","message_count":2,"revision":19,"future":true},\n'
                          b'  {"id":"a","message_count":0} ]\n',
            'z.jsonl': '{"role":"user","content":"你好"}\r\n {"role":"assistant"}'.encode(),
            'z.wal.jsonl': b'{ "tool_call_id":"c", "status":"running" }\n',
            'z.sysprompt': b'\xff\x00 frozen\r\n ', 'a.jsonl': b'', 'a.sysprompt': b'',
        }
        for name, data in self.files.items():
            (self.src / name).write_bytes(data)

    def test_roundtrip(self):
        (self.src / '.lock').touch()
        snapshot(self.src, self.db)
        with closing(sqlite3.connect(self.db)) as db:
            self.assertEqual(db.execute('PRAGMA integrity_check').fetchall(), [('ok',)])
            self.assertEqual(db.execute('SELECT id, revision FROM sessions ORDER BY position').fetchall(),
                             [('z', 19), ('a', 0)])
            lines = [row[0] for row in db.execute('SELECT raw FROM messages ORDER BY seq')]
            self.assertEqual(lines, self.files['z.jsonl'].splitlines(keepends=True))
        before = self.db.read_bytes()
        restore(self.db, self.out)
        self.assertEqual({p.name: p.read_bytes() for p in self.out.iterdir()}, self.files)
        self.assertEqual({p.name: p.read_bytes() for p in self.src.iterdir()}, {**self.files, '.lock': b''})
        self.assertEqual(stat.S_IMODE(self.out.stat().st_mode), 0o700)
        for path in [self.db, *self.out.iterdir()]:
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
        with self.assertRaises(FileExistsError):
            snapshot(self.src, self.db)
        with self.assertRaises(FileExistsError):
            restore(self.db, self.out)
        self.assertEqual(self.db.read_bytes(), before)

    def test_bad_copy(self):
        bad_indexes = [[{'id': sid, 'message_count': 0}] for sid in ('../x', '/x', 'x\\y', '')]
        bad_indexes += [[{'id': 'a', 'message_count': 0}] * 2,
                        [{'id': 'z', 'message_count': 1}, {'id': 'a', 'message_count': 0}]]
        cases = [('index.json', json.dumps(index).encode()) for index in bad_indexes]
        cases += [('index.json', b'{'), ('z.jsonl', b'{}\n{'), ('z.wal.jsonl', b'NaN\n'),
                  ('orphan.jsonl', b''), ('unknown', b'')]
        for name, data in cases:
            with self.subTest(name=name, data=data):
                path = self.src / name
                path.write_bytes(data)
                with self.assertRaises(ValueError):
                    snapshot(self.src, self.db)
                self.assertFalse(self.db.exists())
                path.unlink()
                if name in self.files:
                    path.write_bytes(self.files[name])

    def test_corrupt_archive(self):
        snapshot(self.src, self.db)
        with closing(sqlite3.connect(self.db)) as db, db:
            db.execute("UPDATE sessions SET sysprompt = x'41' WHERE id = 'z'")
        with self.assertRaises(ValueError):
            restore(self.db, self.out)
        self.assertFalse(self.out.exists())

    def test_unsafe_paths(self):
        alias = self.out.parent / 'link'
        alias.symlink_to(self.src, target_is_directory=True)
        for src, db in [(alias, self.db), (self.src, alias / 'file'), (self.src, self.src / 'file'),
                        (self.src / '..' / 'copy', self.db)]:
            with self.subTest(src=src, db=db), self.assertRaises((ValueError, OSError)):
                snapshot(src, db)
        (self.src / 'a.jsonl').unlink()
        (self.src / 'a.jsonl').symlink_to(self.src / 'a.sysprompt')
        with self.assertRaises((ValueError, OSError)):
            snapshot(self.src, self.db)
        self.assertFalse(self.db.exists())


if __name__ == '__main__':
    unittest.main()
