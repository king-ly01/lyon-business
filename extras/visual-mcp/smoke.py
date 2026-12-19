#!/usr/bin/env python3
"""Smoke-test MCP stdio and a sandboxed browser, not game acceptance."""
import argparse
import base64
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import itertools
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
from threading import Thread


PAGE = '''<!doctype html>
<meta charset="utf-8"><link rel="icon" href="data:,">
<button id="paint">Paint</button><input id="key" autocomplete="off"><br>
<canvas width="800" height="400"></canvas>
<script src="/paint.js"></script>'''

SCRIPT = '''const canvas = document.querySelector('canvas');
const key = document.querySelector('#key');
function paint(color) {
  const ctx = canvas.getContext('2d');
  ctx.fillStyle = color;
  ctx.fillRect(0, 0, canvas.width, canvas.height);
}
paint('#202020');
document.querySelector('#paint').addEventListener('click', event => {
  if (!event.isTrusted) return;
  paint('#808080');
  key.focus();
});
key.addEventListener('input', event => {
  if (event.isTrusted && key.value === 'x') paint('#c0c0c0');
});'''


class Handler(SimpleHTTPRequestHandler):
    def log_message(self, *args):
        pass


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def exercise(proc, workspace):
    ids = itertools.count(1)

    def send(method, **fields):
        message = {'jsonrpc': '2.0', 'method': method, **fields}
        proc.stdin.write(json.dumps(message).encode() + b'\n')
        proc.stdin.flush()

    def request(method, **params):
        rid = next(ids)
        send(method, id=rid, params=params)
        line = proc.stdout.readline(3 << 20)
        check(line.endswith(b'\n'), 'Missing or oversized MCP response')
        reply = json.loads(line)
        check(reply['jsonrpc'] == '2.0' and reply['id'] == rid and 'error' not in reply,
              'Invalid or failed JSON-RPC response')
        return reply['result']

    def call(name, **arguments):
        print(name, arguments.get('action', ''), flush=True)
        result = request('tools/call', name=name, arguments=arguments)
        text, *images = result['content']
        check(text['type'] == 'text', 'Missing tool metadata')
        if result['isError'] is not False:
            raise RuntimeError(f"{name}: {text['text'][:80]}")
        meta = json.loads(text['text'])
        check(meta['path'] == '/' and meta['blocked'] == meta['errorCount'] == 0,
              'Unexpected navigation, blocked request or page error')
        if name in ('browser_inspect', 'browser_console'):
            check(meta['errors'] == [], 'Browser reported errors')
        if name in ('browser_screenshot', 'browser_inspect'):
            image, = images
            check(image['type'] == 'image' and image['mimeType'] == 'image/png'
                  and meta['likelyBlank'] is False, 'Expected a nonblank PNG')
            png = base64.b64decode(image['data'], validate=True)
            check(png.startswith(b'\x89PNG\r\n\x1a\n'), 'Invalid screenshot')
            return meta, png
        return meta

    print('initialize', flush=True)
    version = '2025-06-18'
    hello = request('initialize', protocolVersion=version, capabilities={},
                    clientInfo={'name': 'visual-smoke', 'version': '1'})
    check(hello['serverInfo']['name'] == 'lyon-visual' and hello['protocolVersion'] == version
          and 'tools' in hello['capabilities'],
          'MCP initialization failed')
    send('notifications/initialized')
    call('browser_open', path='/')
    initial, before = call('browser_screenshot')
    started = call('browser_record', action='start')
    check(started['recording'] == 'started', 'Recording did not start')

    # Each lighter canvas fill reduces contrast against white, unlike focus/caret changes.
    call('browser_click', selector='#paint')
    clicked, after_click = call('browser_screenshot')
    check(before != after_click and initial['maxChannelStddev'] - clicked['maxChannelStddev'] > 10,
          'Click did not repaint the canvas')
    call('browser_keyboard', key='x', action='press')
    typed, after_key = call('browser_screenshot')
    check(after_click != after_key and clicked['maxChannelStddev'] - typed['maxChannelStddev'] > 10,
          'Keyboard input did not repaint the canvas')

    inspected, _ = call('browser_inspect')
    canvas, = inspected['dom']['canvases']
    check(canvas['visible'] and (canvas['width'], canvas['height']) == (800, 400),
          'Expected the fixture canvas')
    stopped = call('browser_record', action='stop')
    clip = workspace / stopped['recording']
    check(stopped['frames'] > 0 and not Path(stopped['recording']).is_absolute()
          and clip.parent == workspace / 'visual-recordings' and clip.resolve() == clip
          and clip.suffix == '.webm' and clip.is_file() and clip.stat().st_size > 0,
          'Missing or empty WebM recording')
    with clip.open('rb') as stream:
        header = stream.read(256)
    check(header.startswith(b'\x1aE\xdf\xa3') and b'webm' in header, 'Invalid WebM header')
    console = call('browser_console')
    actions = {entry['action'] for entry in console['actions']}
    check({'open', 'click', 'keyboard', 'inspect', 'record'} <= actions, 'Missing browser actions')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--chromium', required=True)
    args = parser.parse_args()
    server = Path(__file__).resolve().with_name('server.py')
    with TemporaryDirectory() as tmp:
        root = Path(tmp).resolve()
        workspace, site = root / 'workspace', root / 'site'
        workspace.mkdir()
        site.mkdir()
        (site / 'index.html').write_text(PAGE, encoding='utf-8')
        (site / 'paint.js').write_text(SCRIPT, encoding='utf-8')
        with ThreadingHTTPServer(('127.0.0.1', 0), partial(Handler, directory=site)) as http:
            thread = Thread(target=http.serve_forever, daemon=True)
            thread.start()
            try:
                command = [sys.executable, '-I', server, '--workspace', workspace, '--allow-write',
                           '--origin', f'http://127.0.0.1:{http.server_port}', '--chromium', args.chromium]
                env = {'HOME': str(root), 'TMPDIR': str(root), 'LANG': 'C.UTF-8', 'PATH': '/usr/bin:/bin'}
                with subprocess.Popen(command, cwd=workspace, env=env, stdin=subprocess.PIPE,
                                      stdout=subprocess.PIPE) as proc:
                    try:
                        exercise(proc, workspace)
                    finally:
                        proc.stdin.close()
                        try:
                            proc.wait(timeout=20)
                        except subprocess.TimeoutExpired:
                            proc.kill()
                            raise
                    check(proc.returncode == 0, 'MCP server exited abnormally')
            finally:
                http.shutdown()
                thread.join()


if __name__ == '__main__':
    main()
