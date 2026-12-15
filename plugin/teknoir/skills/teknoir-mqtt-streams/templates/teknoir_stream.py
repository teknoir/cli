#!/usr/bin/env python3
"""Minimal Python stdlib client for the TeknoirBot keyless read-only MQTT SSE relay.

Drop this file next to an app deployed in namespace `apps` on a shared-desktop TeknoirBot.
No pip packages, no bot key, no Secret, and no TEKNOIRBOT_NAMESPACE are required: the council
sidecar exposes the read-only stream at $TEKNOIRBOT_MQTT_RELAY/mqtt/stream?topic=... (injected
automatically when the Deployment mounts ConfigMap `apps/teknoirbot-env` with `optional: true`).

Usage as a library:

    from teknoir_stream import iter_messages, parse_json

    for topic, payload, meta in iter_messages(["/devices/+/state/#"]):
        doc = parse_json(payload)
        ...

Usage as a standalone quick check:

    python3 teknoir_stream.py /devices/+/state/# --count 5
"""

import argparse
import base64
import http.client
import json
import math
import os
import re
import ssl
import sys
import time
import urllib.parse

DEFAULT_RELAY_URL = "http://teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local:8092/v1"
MAX_TOPICS = 8
MAX_TOPIC_LEN = 256
MAX_EVENT = 1 << 20
IDLE_TIMEOUT = 90.0
BACKOFF_START = 1.0
BACKOFF_MAX = 30.0

LOOPBACK_HOSTS = ("127.0.0.1", "::1", "localhost")
MQTT_RELAY_HOSTS = (
    "teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local",
    "teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local.",
    "teknoirbot-mqtt-relay.teknoir-desktop.svc",
    "teknoirbot-mqtt-relay.teknoir-desktop",
    "teknoirbot-mqtt-relay",
)
DEVICE_LABEL = re.compile(r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")


class StreamError(Exception):
    """Non-retryable stream configuration or permission error."""

    def __init__(self, code, message):
        super().__init__(message)
        self.code = code


class _Retry(Exception):
    def __init__(self, seconds, message):
        super().__init__(message)
        self.seconds = seconds


def validate_topic(topic):
    """Return True if topic matches the Teknoir MQTT stream filter rule."""
    if not isinstance(topic, str) or len(topic) > MAX_TOPIC_LEN:
        return False
    parts = topic.split("/")
    if len(parts) < 5 or parts[0] != "" or parts[1] != "devices":
        return False
    device = parts[2]
    if device != "+" and (len(device) > 63 or not DEVICE_LABEL.match(device)):
        return False
    if parts[3] not in ("state", "events"):
        return False
    if len(parts) == 5 and parts[4] == "#":
        return True
    for segment in parts[4:]:
        if segment == "" or any(c in "+#\x00" for c in segment) or any(c.isspace() for c in segment):
            return False
    return True


def validate_relay_url(url):
    try:
        parts = urllib.parse.urlsplit(url)
        port = parts.port
    except ValueError as exc:
        raise StreamError(2, f"invalid relay URL {url!r}: {exc}") from None
    if not url or parts.scheme not in ("https", "http") or not parts.hostname:
        raise StreamError(2, f"invalid relay URL {url!r}")
    if port is not None and not (1 <= port <= 65535):
        raise StreamError(2, f"invalid relay port in {url!r}")
    if parts.scheme == "http" and parts.hostname not in (LOOPBACK_HOSTS + MQTT_RELAY_HOSTS):
        raise StreamError(
            2,
            f"relay URL must use https or the in-cluster MQTT relay / loopback host (got {url!r})",
        )
    return parts


def parse_json(payload):
    """Decode UTF-8 JSON bytes, returning None if payload is not valid JSON."""
    if not isinstance(payload, (bytes, bytearray)):
        return None
    try:
        return json.loads(payload.decode("utf-8"))
    except (UnicodeDecodeError, ValueError, RecursionError):
        return None


def _retry_after_seconds(value):
    if not value:
        return None
    try:
        seconds = float(value)
    except ValueError:
        return None
    if math.isnan(seconds):
        return None
    return min(max(seconds, BACKOFF_START), 300.0)


def _error_message(response):
    try:
        raw = response.read(65536).decode("utf-8", "replace").strip()
    except (OSError, http.client.HTTPException):
        return "(no message)"
    text = raw
    try:
        doc = json.loads(raw)
    except ValueError:
        doc = None
    if isinstance(doc, dict):
        for key in ("message", "error"):
            val = doc.get(key)
            if isinstance(val, dict):
                val = val.get("message")
            if isinstance(val, str) and val:
                text = val
                break
    return " ".join("".join(ch if ch.isprintable() else " " for ch in str(text)).split())[:300] or "(no message)"


def _open_sse(relay_url, topics, idle_timeout):
    parts = validate_relay_url(relay_url)
    query = urllib.parse.urlencode([("topic", t) for t in topics])
    path = f"{parts.path.rstrip('/')}/mqtt/stream?{query}"
    if parts.scheme == "https":
        conn = http.client.HTTPSConnection(
            parts.hostname, parts.port or 443, timeout=idle_timeout,
            context=ssl.create_default_context(),
        )
    else:
        conn = http.client.HTTPConnection(parts.hostname, parts.port or 80, timeout=idle_timeout)
    try:
        conn.request("GET", path, headers={
            "Accept": "text/event-stream",
            "User-Agent": "teknoir-stream",
        })
        resp = conn.getresponse()
    except (OSError, http.client.HTTPException):
        conn.close()
        raise

    status = resp.status
    if status == 400:
        msg = _error_message(resp)
        conn.close()
        raise StreamError(2, f"stream topics rejected (HTTP 400): {msg}")
    if status in (401, 403):
        msg = _error_message(resp)
        conn.close()
        raise StreamError(3, f"stream access denied (HTTP {status}): {msg}")
    if status == 404:
        msg = _error_message(resp)
        conn.close()
        raise StreamError(1, f"stream route not found (HTTP 404): {msg}")
    if status in (429, 502, 503, 504):
        seconds = _retry_after_seconds(resp.getheader("Retry-After"))
        msg = _error_message(resp)
        conn.close()
        if status == 503 and "live MQTT is not configured" in msg:
            raise StreamError(1, f"platform has no live MQTT: {msg}")
        raise _Retry(seconds, f"stream asked to wait (HTTP {status}): {msg}")
    if status < 200 or status >= 300:
        msg = _error_message(resp)
        conn.close()
        raise StreamError(1, f"stream answered HTTP {status}: {msg}")
    return conn, resp


def _sse_events(response):
    event = ""
    data = []
    size = 0
    while True:
        raw = response.readline(MAX_EVENT + 2)
        if not raw:
            return
        if len(raw) > MAX_EVENT and not raw.endswith(b"\n"):
            raise OSError("a stream line is larger than 1 MiB")
        line = raw.decode("utf-8", "replace").removesuffix("\n").removesuffix("\r")
        if line == "":
            if data:
                yield event or "message", "\n".join(data)
            event, data, size = "", [], 0
            continue
        if line.startswith(":"):
            continue
        field, _, value = line.partition(":")
        value = value.removeprefix(" ")
        if field == "event":
            event = value
        elif field == "data":
            data.append(value)
            size += len(value.encode("utf-8")) + 1
            if size > MAX_EVENT:
                raise OSError("a stream event is larger than 1 MiB")


def _payload_bytes(doc):
    payload = doc.get("payload")
    if isinstance(payload, str):
        return payload.encode("utf-8")
    encoded = doc.get("payloadBase64")
    if isinstance(encoded, str) and encoded:
        try:
            return base64.b64decode(encoded)
        except (ValueError, TypeError):
            return None
    return None


def _sleep(seconds, stop_event):
    if stop_event is not None:
        stop_event.wait(seconds)
    else:
        time.sleep(seconds)


def iter_messages(topics, *, relay_url=None, bot_name=None, stop_event=None, idle_timeout=IDLE_TIMEOUT, on_log=None):
    """Yield (topic, payload_bytes, meta) forever until stop_event is set or a fatal error occurs.

    Automatically reconnects with exponential backoff, honors Retry-After on 429/503, and drops
    messages published by this bot itself (/devices/tb-$TEKNOIRBOT_NAME/) to prevent feedback loops.
    """
    topics = list(topics)
    if not 1 <= len(topics) <= MAX_TOPICS:
        raise StreamError(2, f"need 1 to {MAX_TOPICS} topics")
    for topic in topics:
        if not validate_topic(topic):
            raise StreamError(2, f"invalid stream topic {topic!r}")

    url = (relay_url or os.environ.get("TEKNOIRBOT_MQTT_RELAY") or DEFAULT_RELAY_URL).strip()
    validate_relay_url(url)

    name = (bot_name if bot_name is not None else os.environ.get("TEKNOIRBOT_NAME", "")).strip()
    own_prefix = f"/devices/tb-{name}" if name else ""

    def log(msg):
        if on_log is not None:
            on_log(msg)
        else:
            print(f"teknoir_stream: {msg}", file=sys.stderr, flush=True)

    delay = BACKOFF_START
    while stop_event is None or not stop_event.is_set():
        conn = None
        resp = None
        try:
            conn, resp = _open_sse(url, topics, idle_timeout)
        except _Retry as exc:
            wait = exc.seconds if exc.seconds is not None else delay
            log(f"{exc}; reconnecting in {wait}s")
            _sleep(wait, stop_event)
            delay = min(delay * 2, BACKOFF_MAX)
            continue
        except (OSError, http.client.HTTPException) as exc:
            log(f"connection failed: {exc}; reconnecting in {delay}s")
            _sleep(delay, stop_event)
            delay = min(delay * 2, BACKOFF_MAX)
            continue

        delay = BACKOFF_START
        try:
            for ev_name, data in _sse_events(resp):
                if stop_event is not None and stop_event.is_set():
                    return
                try:
                    doc = json.loads(data)
                except ValueError:
                    continue
                if not isinstance(doc, dict):
                    continue
                if ev_name == "dropped":
                    log(f"dropped {doc.get('count', 0)} message(s): {doc.get('reason', 'unknown')}")
                    continue
                if ev_name == "error":
                    msg = doc.get("message") or doc.get("code") or "stream closed with error"
                    raise StreamError(1, f"platform ended stream: {msg}")
                if ev_name != "message":
                    continue
                topic = doc.get("topic")
                if not isinstance(topic, str) or not topic:
                    continue
                if own_prefix and (topic == own_prefix or topic.startswith(own_prefix + "/")):
                    continue
                payload = _payload_bytes(doc)
                if payload is None:
                    continue
                yield topic, payload, {
                    "retain": bool(doc.get("retain", False)),
                    "ts": doc.get("ts"),
                }
        except (OSError, http.client.HTTPException) as exc:
            if stop_event is not None and stop_event.is_set():
                return
            log(f"stream interrupted: {exc}; reconnecting in {delay}s")
            _sleep(delay, stop_event)
            delay = min(delay * 2, BACKOFF_MAX)
        else:
            if stop_event is not None and stop_event.is_set():
                return
            log(f"stream ended; reconnecting in {delay}s")
            _sleep(delay, stop_event)
            delay = min(delay * 2, BACKOFF_MAX)
        finally:
            if resp is not None:
                try:
                    resp.close()
                except (OSError, http.client.HTTPException):
                    pass
            if conn is not None:
                try:
                    conn.close()
                except (OSError, http.client.HTTPException):
                    pass


def main(argv=None):
    parser = argparse.ArgumentParser(description="Read live Teknoir MQTT messages via the keyless in-cluster SSE relay.")
    parser.add_argument("topics", nargs="+", help="1 to 8 stream topics (e.g. /devices/+/state/#)")
    parser.add_argument("--relay", default=None, help="relay URL (default: $TEKNOIRBOT_MQTT_RELAY)")
    parser.add_argument("--count", type=int, default=0, help="stop after N messages (0 = unlimited)")
    args = parser.parse_args(argv)
    seen = 0
    try:
        for topic, payload, meta in iter_messages(args.topics, relay_url=args.relay):
            text = payload.decode("utf-8", "replace").replace("\r", "\\r").replace("\n", "\\n")
            print(f"{topic} {text}", flush=True)
            seen += 1
            if args.count > 0 and seen >= args.count:
                return 0
    except StreamError as exc:
        print(f"teknoir_stream: {exc}", file=sys.stderr)
        return exc.code
    except KeyboardInterrupt:
        return 0
    return 0


if __name__ == "__main__":
    sys.exit(main())
