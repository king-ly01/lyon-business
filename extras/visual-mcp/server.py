#!/usr/bin/env python3
"""Optional, workspace-scoped visual inspection server for Lyon and Lyon Business."""
import argparse
import asyncio
import base64
from collections import deque
from concurrent.futures import ThreadPoolExecutor
import contextlib
import ctypes
import hashlib
import http.client
import io
import json
import math
import os
import platform
import re
import secrets
import selectors
import socket
import stat
import subprocess
import sys
import threading
import time
from urllib.parse import urlsplit
import warnings

try:
    from PIL import Image, ImageDraw, ImageFont, ImageOps, ImageStat
except (ImportError, OSError):
    raise SystemExit('Pillow unavailable. Install requirements.txt.') from None


MiB = 1 << 20
LINE = 64 * 1024
PIXELS = 32_000_000
VIEW = (1152, 648)
Image.MAX_IMAGE_PIXELS = PIXELS
warnings.simplefilter('error', Image.DecompressionBombWarning)
sys.dont_write_bytecode = True


class Denied(Exception):
    pass


def check(condition, code='invalid_arguments'):
    if not condition:
        raise Denied(code)


def encode(value):
    return json.dumps(value, ensure_ascii=False, allow_nan=False, separators=(',', ':'))


def unique(pairs):
    result = dict(pairs)
    check(len(result) == len(pairs))
    return result


def parse(data):
    def reject(_):
        raise ValueError
    return json.loads(data.decode('utf-8'), object_pairs_hook=unique, parse_constant=reject)


def relative(path):
    check(isinstance(path, str) and 1 <= len(path.encode()) <= 768, 'invalid_path')
    check(not re.search(r'[:\\%?#\x00-\x1f\x7f]', path), 'invalid_path')
    parts = path.split('/')
    check(len(parts) <= 32 and all(p not in ('', '.', '..') and len(p.encode()) <= 255
                                   for p in parts), 'invalid_path')
    return parts


DIR_FLAGS = os.O_RDONLY | os.O_CLOEXEC | os.O_DIRECTORY | os.O_NOFOLLOW


@contextlib.contextmanager
def directory(root, parts, create=False):
    fd = os.dup(root)
    try:
        for part in parts:
            if create:
                try:
                    os.mkdir(part, mode=0o700, dir_fd=fd)
                except FileExistsError:
                    pass
            child = os.open(part, DIR_FLAGS, dir_fd=fd)
            os.close(fd)
            fd = child
        yield fd
    finally:
        os.close(fd)


def absolute(path, executable=False):
    check(path.startswith('/') and path != '/', 'invalid_startup_path')
    parts = relative(path[1:])
    slash = os.open('/', DIR_FLAGS)
    try:
        with directory(slash, parts[:-1] if executable else parts) as fd:
            if not executable:
                return os.dup(fd)
            info = os.stat(parts[-1], dir_fd=fd, follow_symlinks=False)
            check(stat.S_ISREG(info.st_mode) and info.st_mode & 0o111, 'invalid_browser')
            return path
    finally:
        os.close(slash)


class Files:
    def __init__(self, root, writable):
        self.root = root
        self.writable = writable

    def read(self, path, limit):
        parts = relative(path)
        with directory(self.root, parts[:-1]) as fd:
            before = os.stat(parts[-1], dir_fd=fd, follow_symlinks=False)
            check(stat.S_ISREG(before.st_mode) and before.st_nlink == 1, 'unsafe_file')
            flags = os.O_RDONLY | os.O_CLOEXEC | os.O_NONBLOCK | os.O_NOFOLLOW
            with os.fdopen(os.open(parts[-1], flags, dir_fd=fd), 'rb') as stream:
                info = os.fstat(stream.fileno())
                check(os.path.samestat(before, info) and info.st_nlink == 1, 'unsafe_file')
                check(0 < info.st_size <= limit, 'file_size_limit')
                data = stream.read(limit + 1)
                end = os.fstat(stream.fileno())
                check(len(data) == info.st_size and end.st_mtime_ns == info.st_mtime_ns
                      and end.st_nlink == 1, 'file_changed')
                return data

    def create(self, path, data):
        check(self.writable, 'write_not_authorized')
        parts = relative(path)
        with directory(self.root, parts[:-1], True) as fd:
            flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_CLOEXEC | os.O_NOFOLLOW
            try:
                out = os.open(parts[-1], flags, 0o600, dir_fd=fd)
            except FileExistsError:
                raise Denied('already_exists') from None
            with os.fdopen(out, 'wb') as stream:
                stream.write(data)
                stream.flush()
                os.fsync(stream.fileno())


def picture(image):
    image = image.convert('RGB')
    for fmt, quality in [('PNG', 0), ('JPEG', 87), ('JPEG', 65), ('JPEG', 45)]:
        buf = io.BytesIO()
        image.save(buf, fmt, quality=quality)
        if buf.tell() <= 2 * MiB:
            return {'type': 'image', 'mimeType': 'image/' + fmt.lower(),
                    'data': base64.b64encode(buf.getvalue()).decode('ascii')}
    raise Denied('output_limit')


IMAGES = {'.jpg': 'JPEG', '.jpeg': 'JPEG', '.png': 'PNG', '.webp': 'WEBP'}


def photo(files, path, budget):
    fmt = IMAGES.get(os.path.splitext(path)[1].lower())
    check(fmt, 'unsupported_image')
    data = files.read(path, 24 * MiB)
    with Image.open(io.BytesIO(data), formats=[fmt]) as source:
        pixels = source.width * source.height
        check(0 < pixels <= min(PIXELS, budget[0]) and max(source.size) <= 16384,
              'pixel_limit')
        check(not getattr(source, 'is_animated', False), 'static_images_only')
        budget[0] -= pixels
        source.load()
        image = ImageOps.exif_transpose(source)
    return image, hashlib.sha256(data).hexdigest()


def inspect_image(files, a):
    side = a.get('max_side', 1800)
    bg = a.get('background', '#ffffff')
    check(re.fullmatch(r'#[a-fA-F0-9]{6}', bg))
    count = len(a['paths'])
    cell = side // count
    panels, sizes = [], []
    budget = [64_000_000]
    for path in a['paths']:
        image, _ = photo(files, path, budget)
        sizes.append(image.size)
        if 'crop' in a:
            x, y, w, h = a['crop']
            check(w and h and x + w <= image.width and y + h <= image.height, 'crop_outside_image')
            image = image.crop((x, y, x + w, y + h))
        if image.mode not in ('RGB', 'RGBA'):
            image = image.convert('RGBA')
        image.thumbnail((cell, side), Image.Resampling.LANCZOS)
        panels.append(image.convert('RGBA'))
    width = max(panel.width for panel in panels)
    height = max(panel.height for panel in panels)
    canvas = Image.new('RGB', (count * width, height), bg)
    for i, panel in enumerate(panels):
        xy = (i * width + (width - panel.width) // 2, (height - panel.height) // 2)
        canvas.paste(panel, xy, panel)
    return {'order': a['paths'], 'sourceSizes': sizes, 'size': canvas.size}, picture(canvas)


def references(files, a):
    name = a['name']
    check(re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_-]{0,47}', name))
    path = f".{a['client']}/references/{name}.json"
    save = a['action'] == 'save'
    check(save == ('items' in a))
    if save:
        check(files.writable, 'write_not_authorized')
        items = a['items']
    else:
        doc = parse(files.read(path, LINE))
        check(isinstance(doc, dict) and set(doc) == {'version', 'items'} and doc['version'] == 1,
              'invalid_manifest')
        items = doc['items']
        validate(items, STORED)
    budget = [64_000_000]
    rows = []
    for item in items:
        p, purpose = item['path'], item['purpose']
        relative(p)
        check(purpose.strip() and not re.search(r'[\x00-\x1f\x7f]|data:|[A-Za-z0-9+/=]{48}', purpose, re.I))
        check(os.path.splitext(p)[1].lower() in IMAGES, 'unsupported_image')
        if save:
            image, digest = photo(files, p, budget)
            image.close()
            rows.append({'path': p, 'purpose': purpose, 'sha256': digest})
        else:
            check(re.fullmatch('[0-9a-f]{64}', item['sha256']), 'invalid_manifest')
            try:
                digest = hashlib.sha256(files.read(p, 24 * MiB)).hexdigest()
                status = 'unchanged' if digest == item['sha256'] else 'changed'
            except (OSError, Denied):
                status = 'unavailable'
            rows.append({**item, 'status': status})
    if save:
        data = (encode({'version': 1, 'items': rows}) + '\n').encode()
        check(len(data) <= LINE, 'manifest_limit')
        files.create(path, data)
    return {'manifest': path, 'items': rows}, None


# fd: is seekable for a memfd; no file/http/playlist protocol is enabled for input.
def media(binary, args, data, limit, timeout, *, seekable_output=False):
    deadline = time.monotonic() + timeout
    command = ['/usr/bin/' + binary, '-v', 'error', '-max_alloc', str(128 * MiB), *args]
    with contextlib.ExitStack() as stack:
        def memory_file(label):
            return stack.enter_context(os.fdopen(os.memfd_create(label, os.MFD_CLOEXEC), 'w+b'))

        source = memory_file('visual-input')
        source.write(data)
        source.seek(0)
        output = memory_file('visual-output') if seekable_output else subprocess.PIPE
        with subprocess.Popen(command, stdin=source, stdout=output,
                              stderr=subprocess.DEVNULL, cwd='/', close_fds=True,
                              env={'PATH': '/usr/bin:/bin', 'LANG': 'C'}) as proc:
            try:
                if seekable_output:
                    check(proc.wait(timeout=max(0, deadline - time.monotonic())) == 0,
                          'media_processing_failed')
                    check(0 < os.fstat(output.fileno()).st_size <= limit, 'media_output_limit')
                    output.seek(0)
                    return output.read(limit)
                result = bytearray()
                with selectors.DefaultSelector() as poll:
                    poll.register(proc.stdout, selectors.EVENT_READ)
                    while True:
                        left = deadline - time.monotonic()
                        check(left > 0 and poll.select(left), 'media_timeout')
                        chunk = os.read(proc.stdout.fileno(), 65536)
                        if not chunk:
                            break
                        check(len(result) + len(chunk) <= limit, 'media_output_limit')
                        result.extend(chunk)
                check(proc.wait(timeout=max(0, deadline - time.monotonic())) == 0 and result,
                      'media_processing_failed')
                return bytes(result)
            except subprocess.TimeoutExpired:
                raise Denied('media_timeout') from None
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait()


def inspect_video(files, a):
    path = a['path']
    ext = os.path.splitext(path)[1].lower()
    check(ext in ('.mp4', '.webm'), 'unsupported_video')
    data = files.read(path, 96 * MiB)
    if ext == '.mp4':
        check(data[4:8] == b'ftyp', 'invalid_mp4')
        demux = ['-f', 'mov', '-enable_drefs', '0', '-use_absolute_path', '0']
    else:
        check(data.startswith(b'\x1aE\xdf\xa3') and b'webm' in data[:256], 'invalid_webm')
        demux = ['-f', 'matroska']
    codecs = 'h264,hevc,vp8,vp9,av1,libdav1d,libaom-av1'
    source = ['-protocol_whitelist', 'fd', '-codec_whitelist', codecs, '-threads', '1',
              '-max_pixels', '8388608', '-probesize', str(5 * MiB), '-analyzeduration', '5000000',
              *demux, '-i', 'fd:']
    probe = media('ffprobe', ['-select_streams', 'v:0', '-show_entries',
                  'stream=width,height,codec_name,duration:format=duration', '-of', 'json', *source],
                  data, 16384, 6)
    metadata = parse(probe)
    stream = metadata['streams'][0]
    check(stream['codec_name'] in codecs.split(','), 'unsupported_codec')
    w, h = stream['width'], stream['height']
    check(0 < w <= 8192 and 0 < h <= 8192 and w * h <= 8388608, 'pixel_limit')
    seconds = float(stream.get('duration', metadata.get('format', {}).get('duration', 0)))
    check(0.01 <= seconds <= 180, 'video_duration_limit')
    n = a.get('frames', 8)
    tw, th, caption = 448, 252, 26
    frame_bytes = tw * th * 3
    filters = (f'setpts=PTS-STARTPTS,fps=fps={n}/{seconds:.8f}:start_time=0:round=near,'
               f'scale={tw}:{th}:force_original_aspect_ratio=decrease,'
               f'pad={tw}:{th}:(ow-iw)/2:(oh-ih)/2,setsar=1,tpad=stop_mode=clone:stop={n}')
    raw = media('ffmpeg', ['-nostdin', '-filter_threads', '1', *source,
                '-map', '0:v:0', '-an', '-sn', '-dn', '-vf', filters, '-frames:v', str(n),
                '-threads', '1', '-pix_fmt', 'rgb24', '-f', 'rawvideo', 'pipe:1'],
                data, frame_bytes * n, 25)
    check(len(raw) == frame_bytes * n, 'incomplete_frames')
    cols = math.ceil(math.sqrt(n))
    sheet = Image.new('RGB', (tw * cols, (th + caption) * math.ceil(n / cols)), '#181a20')
    draw = ImageDraw.Draw(sheet)
    font = ImageFont.load_default(size=16)
    stamps = []
    for i in range(n):
        x, y = i % cols * tw, i // cols * (th + caption)
        start = frame_bytes * i
        frame = Image.frombytes('RGB', (tw, th), raw[start:start + frame_bytes])
        sheet.paste(frame, (x, y))
        t = round((i + 0.5) * seconds / n, 3)
        stamps.append(t)
        draw.text((x + 9, y + th + 4), f'{i + 1:02}   {t:.3f} s', fill='white', font=font)
    return {'durationSeconds': seconds, 'sampleSeconds': stamps, 'sourceSize': [w, h]}, picture(sheet)


def webm(pixels, frames, duration):
    rate = frames / max(duration, 0.25)
    return media('ffmpeg', ['-nostdin', '-protocol_whitelist', 'fd', '-f', 'rawvideo',
                 '-pixel_format', 'rgb24', '-video_size', f'{VIEW[0]}x{VIEW[1]}',
                 '-framerate', f'{rate:.5f}', '-i', 'fd:', '-an', '-c:v', 'libvpx',
                 '-deadline', 'realtime', '-cpu-used', '6', '-threads', '2', '-b:v', '1800k',
                 '-pix_fmt', 'yuv420p', '-fs', str(8 * MiB), '-f', 'webm', '-fd', '1', 'fd:'],
                 pixels, 8 * MiB, 18, seekable_output=True)


# The sole HTTP broker thread is started BEFORE installing this per-thread filter.
# Chromium, the Playwright driver and their children inherit the socket restriction.
def offline_children():
    machine = platform.machine()
    check(machine in ('x86_64', 'aarch64'), 'browser_platform_unsupported')
    arch, sock, pair = ((0xc000003e, 41, 53) if machine == 'x86_64'
                        else (0xc00000b7, 198, 199))

    class Instruction(ctypes.Structure):
        _fields_ = [('code', ctypes.c_ushort), ('jt', ctypes.c_ubyte),
                    ('jf', ctypes.c_ubyte), ('k', ctypes.c_uint)]

    class Program(ctypes.Structure):
        _fields_ = [('length', ctypes.c_ushort), ('filter', ctypes.POINTER(Instruction))]

    load, eq, ret = 0x20, 0x15, 0x06
    allow, deny = 0x7fff0000, 0x00050001
    rules = [(load, 0, 0, 4), (eq, 1, 0, arch), (ret, 0, 0, deny), (load, 0, 0, 0),
             (0x35, 0, 1, 0x40000000), (ret, 0, 0, deny),  # x32
             (eq, 0, 1, 425), (ret, 0, 0, deny),  # io_uring_setup
             (eq, 2, 0, sock), (eq, 1, 0, pair), (ret, 0, 0, allow),
             (load, 0, 0, 16), (eq, 2, 0, socket.AF_UNIX), (eq, 1, 0, socket.AF_NETLINK),
             (ret, 0, 0, deny), (ret, 0, 0, allow)]
    code = (Instruction * len(rules))(*(Instruction(*r) for r in rules))
    program = Program(len(rules), code)
    prctl = ctypes.CDLL(None).prctl
    check(prctl(38, 1, 0, 0, 0) == 0 and prctl(22, 2, ctypes.byref(program), 0, 0) == 0,
          'browser_isolation_unavailable')


def origin_info(origin):
    match = re.fullmatch(r'http://(127\.0\.0\.1|localhost|\[::1\]):([1-9][0-9]{0,4})', origin)
    check(match and 1 <= int(match[2]) <= 65535 and int(match[2]) != 80, 'invalid_origin')
    return ('::1' if match[1] == '[::1]' else '127.0.0.1', int(match[2]))


def site_path(path):
    check(re.fullmatch(r'/[a-zA-Z0-9._~/+-]*', path) and '//' not in path
          and not {'.', '..'}.intersection(path.split('/')), 'invalid_site_path')
    return path


CSP = ("sandbox allow-scripts allow-same-origin allow-pointer-lock; default-src 'self'; "
       "script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; "
       "img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self' data:; "
       "object-src 'none'; frame-src 'none'; worker-src 'none'; form-action 'none'; base-uri 'none'")


def fetch(origin, url, method, range_header, limit):
    host, port = origin_info(origin)
    u = urlsplit(url)
    check(u.scheme == 'http' and u.netloc == origin[7:] and not u.fragment and len(url) <= 4096)
    check(method in ('GET', 'HEAD') and u.path.startswith('/') and not u.path.startswith('//'))
    target = u.path + (('?' + u.query) if u.query else '')
    check(not re.search(r'[\\\x00-\x20\x7f]', target))
    headers = {'Host': u.netloc, 'Connection': 'close', 'Accept-Encoding': 'identity'}
    if re.fullmatch(r'bytes=[0-9]{1,12}-[0-9]{0,12}', range_header):
        headers['Range'] = range_header
    conn = http.client.HTTPConnection(host, port, timeout=3)
    sock = socket.socket(socket.AF_INET6 if host == '::1' else socket.AF_INET, socket.SOCK_STREAM)
    sock.settimeout(3)

    def interrupt():
        with contextlib.suppress(OSError):
            sock.shutdown(socket.SHUT_RDWR)

    timer = threading.Timer(6, interrupt)
    try:
        sock.connect((host, port))
        conn.sock = sock
        timer.start()
        conn.request(method, target, headers=headers)
        with conn.getresponse() as response:
            check(response.status in (200, 204, 206, 400, 403, 404, 405, 416, 500))
            check(not response.getheader('Content-Disposition') and
                  response.getheader('Content-Encoding', 'identity').lower() == 'identity')
            result = {'content-security-policy': CSP, 'cache-control': 'no-store',
                      'x-content-type-options': 'nosniff', 'referrer-policy': 'no-referrer',
                      'permissions-policy': 'camera=(), microphone=(), geolocation=(), payment=()'}
            for key in ('content-type', 'accept-ranges', 'content-range'):
                value = response.getheader(key)
                if value and re.fullmatch(r'[ -~]{1,180}', value):
                    result[key] = value
            body = response.read(limit + 1)
            check(len(body) <= limit)
            return response.status, result, body
    finally:
        timer.cancel()
        conn.close()
        sock.close()


DOM = '''() => ({
  ready: document.readyState,
  elements: document.getElementsByTagName('*').length,
  images: document.images.length,
  incompleteImages: Array.from(document.images).filter(x => !x.complete || !x.naturalWidth).length,
  videos: document.querySelectorAll('video').length,
  canvasCount: document.querySelectorAll('canvas').length,
  canvases: Array.from(document.querySelectorAll('canvas')).slice(0,16).map(c => {
    const b = c.getBoundingClientRect(); const s = getComputedStyle(c);
    return {width:c.width,height:c.height,cssWidth:Math.round(b.width),cssHeight:Math.round(b.height),
      visible:b.width>0 && b.height>0 && b.right>0 && b.bottom>0 && b.x<innerWidth && b.y<innerHeight
        && s.visibility==='visible' && Number(s.opacity)>0};
  })
})'''


def screenshot_image(raw):
    check(len(raw) <= 5 * MiB, 'screenshot_limit')
    with Image.open(io.BytesIO(raw), formats=['PNG']) as image:
        check(image.size == VIEW, 'unexpected_viewport')
        return image.convert('RGB')


def visual_stats(image):
    small = image.resize((96, 54), Image.Resampling.BOX)
    deviation = max(ImageStat.Stat(small).stddev)
    return {'likelyBlank': deviation < 3, 'maxChannelStddev': round(deviation, 2), 'viewport': VIEW}


class Browser:
    def __init__(self, options, files):
        self.origin = options.origin
        self.chrome = options.chromium
        self.files = files
        self.driver = self.browser = self.context = self.page = None
        self.history = deque(maxlen=40)
        self.errors = deque(maxlen=24)
        self.blocked = self.requests = self.received = 0
        self.fault = False
        self.recording = None
        self.isolated = False
        self.broker = ThreadPoolExecutor(max_workers=1)
        self.lock = asyncio.Lock()
        self.capture_lock = asyncio.Lock()

    def allowed(self, url):
        return url.startswith(self.origin + '/')

    def path(self):
        if self.page and self.allowed(self.page.url):
            return urlsplit(self.page.url).path[:256]
        return None

    def event(self, action, **detail):
        self.history.append({'action': action, 'path': self.path(), **detail})

    def error(self, text, source, line=None):
        # Do not deliver credentials, arbitrary page text or stack traces to the client.
        match = re.search(r'\b(TypeError|SyntaxError|ReferenceError|RangeError|DOMException|'
                          r'SecurityError|WebGL|CORS|Content Security Policy|404|403|500|'
                          r'Failed to fetch|Failed to load resource|Unhandled rejection)\b', text[:1024], re.I)
        self.errors.append({'source': source, 'category': match[0] if match else 'Error', 'line': line})

    def console(self, message):
        if message.type == 'error':
            self.error(message.text, 'console', message.location.get('lineNumber'))

    def navigated(self, frame):
        if frame == self.page.main_frame and self.allowed(frame.url):
            self.event('navigation')
        else:
            self.fault = True
            self.blocked += 1
            asyncio.create_task(self.close_page(self.page))

    async def close_page(self, page):
        with contextlib.suppress(Exception):
            await page.close(run_before_unload=False)

    async def popup(self, page):
        self.blocked += 1
        await self.close_page(page)

    async def route(self, route):
        req = route.request
        try:
            check(not self.fault and self.allowed(req.url) and req.frame == self.page.main_frame)
            check(req.method in ('GET', 'HEAD') and req.resource_type not in
                  ('websocket', 'eventsource', 'manifest', 'other-worker'))
            async with self.lock:
                self.requests += 1
                limit = min(12 * MiB, 64 * MiB - self.received)
                check(self.requests <= 240 and limit > 0 and not self.fault)
                args = (self.origin, req.url, req.method, req.headers.get('range', ''), limit)
                status, headers, body = await asyncio.get_running_loop().run_in_executor(self.broker, fetch, *args)
                self.received += len(body)
            if req.is_navigation_request():
                check(headers.get('content-type', '').split(';')[0].strip().lower() == 'text/html')
            if status >= 400:
                self.error(str(status), 'http')
            await route.fulfill(status=status, headers=headers, body=body)
        except Exception:
            self.blocked += 1
            with contextlib.suppress(Exception):
                await route.abort('blockedbyclient')

    async def start(self):
        check(os.geteuid() != 0, 'browser_requires_non_root')
        if not self.isolated:
            await asyncio.get_running_loop().run_in_executor(self.broker, threading.get_ident)
            offline_children()
            self.isolated = True
        if self.context:
            return
        from playwright.async_api import async_playwright
        if not self.driver:
            self.driver = await async_playwright().start()
        env = {k: os.environ[k] for k in ('HOME', 'LANG', 'PATH', 'TMPDIR') if k in os.environ}
        self.browser = await self.driver.chromium.launch(headless=True, chromium_sandbox=True,
            executable_path=self.chrome, timeout=15000, env=env,
            args=['--disable-background-networking', '--disable-quic', '--disable-extensions',
                  '--disable-sync', '--no-first-run', '--disable-breakpad',
                  '--force-webrtc-ip-handling-policy=disable_non_proxied_udp'])
        self.context = await self.browser.new_context(viewport={'width': VIEW[0], 'height': VIEW[1]},
            device_scale_factor=1, accept_downloads=False, service_workers='block', permissions=[],
            bypass_csp=False, ignore_https_errors=False)
        self.context.set_default_timeout(4000)
        await self.context.route(re.compile('.*'), self.route)
        await self.context.route_web_socket(re.compile('.*'), lambda ws: ws.close())
        self.page = await self.context.new_page()
        self.cdp = await self.context.new_cdp_session(self.page)
        await self.cdp.send('Page.setDownloadBehavior', {'behavior': 'deny'})
        self.context.on('page', self.popup)
        self.page.on('download', lambda d: d.cancel())
        self.page.on('framenavigated', self.navigated)
        self.page.on('console', self.console)
        self.page.on('pageerror', lambda exc: self.error(str(exc), 'pageerror'))

    async def reset(self):
        if self.recording:
            self.recording.cancel()
            await asyncio.gather(self.recording, return_exceptions=True)
            self.recording = None
        for obj in (self.context, self.browser):
            if obj:
                with contextlib.suppress(Exception):
                    await asyncio.wait_for(obj.close(), 5)
        self.context = self.browser = self.page = None
        self.fault = False
        self.errors.clear()
        self.history.clear()

    async def close(self):
        await self.reset()
        if self.driver:
            with contextlib.suppress(Exception):
                await asyncio.wait_for(self.driver.stop(), 5)
        self.broker.shutdown(wait=False, cancel_futures=True)

    def guard(self):
        check(self.page and not self.page.is_closed() and not self.fault and self.path(),
              'open_allowed_page_first')

    async def inspect_dom(self):
        tree = await self.cdp.send('Page.getFrameTree')
        frame = tree['frameTree']['frame']
        check(self.allowed(frame['url']), 'navigation_failed')
        world = await self.cdp.send('Page.createIsolatedWorld', {
            'frameId': frame['id'], 'worldName': 'lyon-visual-inspection'})
        reply = await self.cdp.send('Runtime.evaluate', {
            'expression': '(' + DOM + ')()', 'contextId': world['executionContextId'],
            'returnByValue': True, 'timeout': 2000})
        check('exceptionDetails' not in reply, 'dom_inspection_failed')
        return reply['result']['value']

    async def snap(self):
        async with self.capture_lock:
            self.guard()
            raw = await self.page.screenshot(type='png', full_page=False, timeout=3500)
            self.guard()
            return screenshot_image(raw)

    async def capture(self, stop):
        start = time.monotonic()
        data = bytearray()
        frames = 0
        while frames < 24 and time.monotonic() - start < 6:
            image = await self.snap()
            data.extend(image.tobytes())
            frames += 1
            delay = min(0.25, start + 6 - time.monotonic())
            if stop.is_set() or delay <= 0:
                break
            try:
                await asyncio.wait_for(stop.wait(), delay)
                break
            except asyncio.TimeoutError:
                pass
        return data, frames, min(6, time.monotonic() - start)

    async def record(self, a):
        check(self.files.writable, 'write_not_authorized')
        if a['action'] == 'start':
            check(not self.recording, 'stop_previous_recording')
            self.stop = asyncio.Event()
            self.recording = asyncio.create_task(self.capture(self.stop))
            return {'recording': 'started', 'maxSeconds': 6}
        task = self.recording
        check(task, 'no_recording')
        self.stop.set()
        try:
            data, frames, duration = await task
        finally:
            self.recording = None
        self.guard()
        clip = await asyncio.to_thread(webm, data, frames, duration)
        self.guard()
        path = 'visual-recordings/' + secrets.token_hex(16) + '.webm'
        self.files.create(path, clip)
        return {'recording': path, 'frames': frames, 'seconds': round(duration, 2)}

    async def call(self, name, a):
        check(self.origin, 'origin_not_authorized')
        action = name[8:]
        detail, extra, result = {}, {}, None
        if action == 'open':
            path = site_path(a.get('path', '/'))
            if self.fault or (self.page and self.page.is_closed()):
                await self.reset()
            try:
                await self.start()
                self.requests = self.received = 0
                response = await self.page.goto(self.origin + path, wait_until='domcontentloaded', timeout=12000)
                check(response is None or response.ok, 'navigation_failed')
                self.guard()
            except Exception:
                await self.reset()
                raise
        else:
            self.guard()
        page = self.page
        if action == 'click':
            button = a.get('button', 'left')
            if 'selector' in a:
                s = a['selector']
                check('x' not in a and 'y' not in a and '>>' not in s and s.strip())
                await page.locator('css=' + s).click(button=button, timeout=3500)
                detail = {'target': 'css', 'button': button}
            else:
                check('x' in a and 'y' in a)
                await page.mouse.click(a['x'], a['y'], button=button)
                detail = a
        elif action == 'keyboard':
            key = a['key']
            check(re.fullmatch(r'[a-zA-Z0-9]|Arrow(Up|Down|Left|Right)|Space|Enter|Escape|Tab|Backspace|Shift', key))
            await getattr(page.keyboard, a.get('action', 'press'))(key)
            detail = a
        elif action == 'mouse':
            kind = a['action']
            mouse = page.mouse
            if kind == 'move':
                check(set(a) == {'action', 'x', 'y'})
                await mouse.move(a['x'], a['y'], steps=4)
            elif kind == 'wheel':
                check(set(a) == {'action', 'dx', 'dy'})
                await mouse.wheel(a['dx'], a['dy'])
            else:
                check(set(a) <= {'action', 'button'})
                await getattr(mouse, kind)(button=a.get('button', 'left'))
            detail = a
        elif action == 'wait':
            await asyncio.sleep(a['ms'] / 1000)
            detail = a
        elif action in ('inspect', 'screenshot'):
            if action == 'inspect':
                extra['dom'] = await self.inspect_dom()
            image = await self.snap()
            extra.update(visual_stats(image))
            result = picture(image)
        elif action == 'record':
            extra = await self.record(a)
            detail = a
        self.guard()
        self.event(action, **{'input': detail})
        meta = {'path': self.path(), 'blocked': self.blocked, 'errorCount': len(self.errors), **extra}
        if action in ('inspect', 'console'):
            meta.update(actions=list(self.history), errors=list(self.errors))
        return meta, result


def string(limit):
    return {'type': 'string', 'minLength': 1, 'maxLength': limit}


def choice(*values):
    return {'type': 'string', 'enum': list(values)}


def integer(lo, hi):
    return {'type': 'integer', 'minimum': lo, 'maximum': hi}


def array(items, hi, lo=1):
    return {'type': 'array', 'items': items, 'minItems': lo, 'maxItems': hi}


def obj(props, *required):
    return {'type': 'object', 'properties': props, 'required': list(required), 'additionalProperties': False}


def validate(value, spec):
    kind = spec['type']
    if kind == 'object':
        check(type(value) is dict and set(spec['required']) <= value.keys() <= spec['properties'].keys())
        for key, item in value.items():
            validate(item, spec['properties'][key])
    elif kind == 'array':
        check(type(value) is list and spec['minItems'] <= len(value) <= spec['maxItems'])
        for item in value:
            validate(item, spec['items'])
    elif kind == 'integer':
        check(type(value) is int and spec['minimum'] <= value <= spec['maximum'])
    elif 'enum' in spec:
        check(value in spec['enum'])
    else:
        check(type(value) is str and spec['minLength'] <= len(value) <= spec['maxLength'])
        value.encode('utf-8')


PATH = string(768)
ITEM = {'path': PATH, 'purpose': string(160)}
STORED = array(obj({**ITEM, 'sha256': string(64)}, 'path', 'purpose', 'sha256'), 8)
XY = {'x': integer(0, VIEW[0] - 1), 'y': integer(0, VIEW[1] - 1)}
BUTTON = choice('left', 'middle', 'right')
TOOLS = {}


def tool(name, description, schema):
    TOOLS[name] = {'name': name, 'description': description, 'inputSchema': schema}


tool('inspect_video', '只读本地 MP4/WebM，按等长区间中点生成带秒数的拼图，默认 8 帧。',
     obj({'path': PATH, 'frames': integer(4, 16)}, 'path'))
tool('inspect_image', '按 paths 顺序并排查看相对路径图片。crop=[x,y,w,h] 应用于每张原图，background=#RRGGBB。',
     obj({'paths': array(PATH, 6), 'crop': array(integer(0, 16384), 4, 4),
          'background': string(7), 'max_side': integer(256, 2048)}, 'paths'))
tool('references', '仅在明确要求时使用。save 必传 items，新建具名清单；load 禁传 items，仅返回清单及哈希核验，不返回图片。',
     obj({'action': choice('save', 'load'), 'client': choice('lyon', 'lyon-business'), 'name': string(48),
          'items': array(obj(ITEM, 'path', 'purpose'), 8)}, 'action', 'client', 'name'))
tool('browser_open', '打开获准本地源的站内路径，默认 /，不得传 URL。复用隔离上下文。', obj({'path': string(512)}))
tool('browser_click', '点击单一 CSS selector 或视口像素 x,y，二选一。',
     obj({**XY, 'selector': string(180), 'button': BUTTON}))
tool('browser_keyboard', '单键：字母、数字、ArrowUp/Down/Left/Right、Space、Enter、Escape、Tab、Backspace、Shift。',
     obj({'key': string(12), 'action': choice('press', 'down', 'up')}, 'key'))
tool('browser_mouse', 'move 传 x,y；wheel 传 dx,dy；down/up 可传 button。',
     obj({'action': choice('move', 'down', 'up', 'wheel'), **XY, 'button': BUTTON,
          'dx': integer(-2000, 2000), 'dy': integer(-2000, 2000)}, 'action'))
tool('browser_wait', '在当前页面等待有限毫秒数。', obj({'ms': integer(0, 5000)}, 'ms'))
tool('browser_screenshot', '截图当前 1152×648 视口并估计是否近乎纯色。', obj({}))
tool('browser_console', '最近脱敏错误类别、行号、浏览器实际路径和操作记录。', obj({}))
tool('browser_record', '仅明确授权时 start 开始最多 6 秒采样，stop 编码写入全新 WebM，返回工作区相对路径。',
     obj({'action': choice('start', 'stop')}, 'action'))
tool('browser_inspect', '返回实际路径与操作、脱敏错误、canvas/DOM 指标、空白估计和视口截图。', obj({}))


async def invoke(browser, name, args):
    try:
        validate(args, TOOLS[name]['inputSchema'])
        local = {'references': references, 'inspect_image': inspect_image, 'inspect_video': inspect_video}
        if name in local:
            meta, image = await asyncio.to_thread(local[name], browser.files, args)
        else:
            meta, image = await asyncio.wait_for(browser.call(name, args), 40)
        content = [{'type': 'text', 'text': encode(meta)}]
        if image:
            content.append(image)
        return {'content': content, 'isError': False}
    except Denied as exc:
        code = str(exc)
    except (asyncio.TimeoutError, TimeoutError):
        code = 'operation_timeout'
        if name.startswith('browser_'):
            await browser.reset()
    except (ImportError, ModuleNotFoundError):
        code = 'dependency_unavailable'
    except Exception:
        code = 'browser_operation_failed' if name.startswith('browser_') else 'input_or_media_unavailable'
    return {'content': [{'type': 'text', 'text': code}], 'isError': True}


VERSIONS = ('2025-11-25', '2025-06-18', '2025-03-26', '2024-11-05')


def error(rid, code, message):
    return {'jsonrpc': '2.0', 'id': rid, 'error': {'code': code, 'message': message}}


async def dispatch(browser, msg):
    if not (type(msg) is dict and msg.get('jsonrpc') == '2.0' and type(msg.get('method')) is str):
        return error(None, -32600, 'Invalid request')
    if 'id' not in msg:
        return None
    rid, method, params = msg['id'], msg['method'], msg.get('params', {})
    if not ((type(rid) is int and abs(rid) < 2**53) or (type(rid) is str and len(rid) <= 128)):
        return error(None, -32600, 'Invalid request')
    if type(rid) is str:
        try:
            rid.encode('utf-8')
        except UnicodeEncodeError:
            return error(None, -32600, 'Invalid request')
    if type(params) is not dict:
        return error(rid, -32602, 'Invalid params')
    if method == 'initialize':
        version = params.get('protocolVersion')
        result = {'protocolVersion': version if version in VERSIONS else VERSIONS[0],
                  'capabilities': {'tools': {'listChanged': False}},
                  'serverInfo': {'name': 'lyon-visual', 'version': '1.0.0'}}
    elif method == 'ping':
        result = {}
    elif method == 'tools/list':
        result = {'tools': list(TOOLS.values())}
    elif method == 'tools/call':
        name = params.get('name')
        if type(name) is not str or name not in TOOLS:
            return error(rid, -32602, 'Unknown tool')
        result = await invoke(browser, name, params.get('arguments', {}))
    else:
        return error(rid, -32601, 'Method not found')
    return {'jsonrpc': '2.0', 'id': rid, 'result': result}


def read_line():
    data = sys.stdin.buffer.readline(LINE + 1)
    if len(data) > LINE:
        while data and not data.endswith(b'\n'):
            data = sys.stdin.buffer.readline(LINE + 1)
        return None
    return data


async def serve(options, files):
    browser = Browser(options, files)
    try:
        while True:
            line = await asyncio.to_thread(read_line)
            if line == b'':
                break
            try:
                msg = parse(line)
            except (ValueError, TypeError, RecursionError, Denied):
                msg = None
                response = error(None, -32700, 'Invalid JSON')
            else:
                response = None
            try:
                if response is None:
                    response = await dispatch(browser, msg)
                if response is None:
                    continue
                payload = encode(response).encode('utf-8')
                if len(payload) + 1 >= 3 * MiB:
                    payload = encode(error(response['id'], -32603, 'Output limit')).encode()
            except Exception:
                payload = encode(error(None, -32603, 'Internal error')).encode()
            sys.stdout.buffer.write(payload + b'\n')
            sys.stdout.buffer.flush()
    finally:
        await browser.close()


class Options(argparse.ArgumentParser):
    def error(self, message):
        self.exit(2, 'Invalid startup options. See --help.\n')


def main():
    parser = Options(allow_abbrev=False)
    parser.add_argument('--workspace', required=True, help='absolute workspace directory')
    parser.add_argument('--origin', help='one loopback HTTP origin with explicit port')
    parser.add_argument('--chromium', help='trusted absolute path to Chromium executable')
    parser.add_argument('--allow-write', action='store_true', help='enable explicit save/record only')
    options = parser.parse_args()
    if options.origin:
        origin_info(options.origin)
    if options.chromium is not None:
        check(options.origin, 'origin_required')
        absolute(options.chromium, executable=True)
    root = absolute(options.workspace)
    try:
        keep = {'HOME', 'LANG', 'TMPDIR', 'PLAYWRIGHT_BROWSERS_PATH'}
        for key in list(os.environ):
            if key not in keep:
                del os.environ[key]
        os.environ['PATH'] = '/usr/bin:/bin'
        # Never mix third-party diagnostics or sensitive paths into the MCP transport.
        with open(os.devnull, 'wb') as null:
            os.dup2(null.fileno(), 2)
        asyncio.run(serve(options, Files(root, options.allow_write)))
    finally:
        os.close(root)


if __name__ == '__main__':
    try:
        main()
    except (KeyboardInterrupt, BrokenPipeError):
        pass
    except Exception:
        sys.stderr.write('Visual server unavailable. Check paths, permissions and dependencies.\n')
        sys.exit(1)
