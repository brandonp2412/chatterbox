#!/usr/bin/env python3
"""Marketplace-only auto-replies through mautrix-meta's encrypted Matrix rooms.

On every start a fresh /sync anchor is established and its entire timeline is
discarded. Existing conversations are NEVER backfilled or replied to on startup.
"""
from __future__ import annotations

import argparse
import asyncio
import fcntl
import hashlib
import importlib.util
import json
import logging
import os
import re
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

from nio import AsyncClient, AsyncClientConfig, MegolmEvent, RoomMessageText, RoomSendResponse, RoomMessagesResponse, SyncResponse
from nio.exceptions import OlmUnverifiedDeviceError

HOME = Path.home()
CONFIG_PATH = HOME / ".config/marketplace-replies/config.json"
STATE_PATH = HOME / ".local/state/marketplace-replies/state.json"
DEFAULT_MATRIX_ENV = HOME / "matrix-nio-mcp/.env"
MARKETPLACE_NAME = "Marketplace"
MAX_MESSAGE_AGE_MS = 120_000
MAX_SEEN = 4096
NUMERIC_OFFER_PATTERN = r"(?i)^\s*(?:NZD\s*)?\$?\s*\d+(?:\.\d{1,2})?\s*(?:NZD|dollars?)?\s*[?!.]?\s*$"
QUICK_RESPONSE_PROMPT = "Send a quick response"
LOG = logging.getLogger("marketplace-replies")


def read_env(path: Path) -> dict[str, str]:
    if not path.is_file():
        raise RuntimeError("Matrix session environment file is missing")
    values = {}
    for line in path.read_text().splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        values[key] = value.strip().strip('"').strip("'")
    return values


def load_config(path: Path) -> dict:
    cfg = json.loads(path.read_text())
    required = {"marketplace_space_id", "rules", "send_enabled", "self_senders"}
    if not required.issubset(cfg):
        raise ValueError(f"Missing config keys: {sorted(required - cfg.keys())}")
    if not cfg["marketplace_space_id"].startswith("!"):
        raise ValueError("marketplace_space_id must be a Matrix room ID")
    if not isinstance(cfg["send_enabled"], bool):
        raise ValueError("send_enabled must be boolean")
    if not isinstance(cfg["rules"], list):
        raise ValueError("rules must be a list")
    if not isinstance(cfg["self_senders"], list) or not cfg["self_senders"]:
        raise ValueError("self_senders must contain the account's double puppet")
    for rule in cfg["rules"]:
        if not rule.get("pattern") or not rule.get("reply"):
            raise ValueError("Each rule needs a pattern and reply")
        re.compile(rule["pattern"])
    cfg.setdefault("reply_once", True)
    cfg.setdefault("reply_cooldown_seconds", 300)
    cfg.setdefault("refresh_interval_seconds", 300)
    cfg.setdefault("reply_delay_seconds", 3)
    return cfg


def write_atomic(path: Path, obj: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    os.chmod(path.parent, 0o700)
    fd, tmp = tempfile.mkstemp(prefix=".state-", dir=path.parent)
    try:
        with os.fdopen(fd, "w") as out:
            os.fchmod(out.fileno(), 0o600)
            json.dump(obj, out, separators=(",", ":"))
            out.flush()
            os.fsync(out.fileno())
        os.replace(tmp, path)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)


def classify_marketplace_room(space_id: str, room_state: list[dict], space_children: set[str], room_id: str) -> bool:
    if room_id not in space_children:
        return False
    has_parent = any(e.get("type") == "m.space.parent" and e.get("state_key") == space_id
                     for e in room_state)
    bridges = [e.get("content", {}) for e in room_state if e.get("type") == "m.bridge"]
    return has_parent and any(
        b.get("protocol", {}).get("id") == "facebookgo"
        and str(b.get("channel", {}).get("id", "")).isdigit()
        for b in bridges
    )


def recent_inbound(event, started_ms: int, now_ms: int) -> bool:
    stamp = getattr(event, "server_timestamp", 0)
    return isinstance(event, RoomMessageText) and (
        started_ms <= stamp <= now_ms + 15_000
        and now_ms - stamp <= MAX_MESSAGE_AGE_MS
    )


def choose_reply(text: str, rules: list[dict], fired_patterns: set[str]) -> tuple[int, dict] | None:
    for idx, rule in enumerate(rules):
        if rule["pattern"] not in fired_patterns and re.search(rule["pattern"], text):
            return idx, rule
    return None


class MatrixAPI:
    def __init__(self, homeserver: str, token: str):
        self.root = homeserver.rstrip("/") + "/_matrix/client/v3/"
        self.headers = {"Authorization": "Bearer " + token}

    def get(self, path: str) -> dict | list:
        req = urllib.request.Request(self.root + path, headers=self.headers)
        with urllib.request.urlopen(req, timeout=20) as response:
            return json.load(response)

    async def fetch(self, path: str) -> dict | list:
        return await asyncio.to_thread(self.get, path)

    @staticmethod
    def room_path(room: str, suffix: str) -> str:
        return "rooms/" + urllib.parse.quote(room, safe="") + "/" + suffix

    async def state(self, room: str) -> list[dict]:
        return await self.fetch(self.room_path(room, "state"))

    async def messages(self, room: str, limit: int = 100, start: str = "") -> dict:
        suffix = f"messages?dir=b&limit={limit}"
        if start:
            suffix += "&from=" + urllib.parse.quote(start, safe="")
        return await self.fetch(self.room_path(room, suffix))


class Bot:
    def __init__(self, config: dict, env: dict, state_path: Path, *, client=None):
        self.cfg = config
        self.env = env
        self.state_path = state_path
        self.user_id = env["MATRIX_USER_ID"]
        self.self_senders = {self.user_id, *config["self_senders"]}
        self.api = MatrixAPI(env["MATRIX_HOMESERVER_URL"], env["MATRIX_ACCESS_TOKEN"])
        self.client = client
        self.trust_own_device = None
        if self.client is None:
            self.client = AsyncClient(
                env["MATRIX_HOMESERVER_URL"], self.user_id,
                store_path=env["MATRIX_STORE_PATH"],
                config=AsyncClientConfig(store_sync_tokens=False),
            )
            self.client.restore_login(self.user_id, env["MATRIX_DEVICE_ID"], env["MATRIX_ACCESS_TOKEN"])
            self.client.loaded_sync_token = ""
        self.allowed_rooms: set[str] = set()
        self.started_ms = 0
        self.state = {"manual_rooms": [], "rules_fired": {}, "last_reply_ms": {},
                      "attempts": {}, "seen": [], "bot_echoes": {}}
        if self.state_path.exists():
            existing = json.loads(self.state_path.read_text())
            for key in self.state:
                if key in existing:
                    self.state[key] = existing[key]
        self._seen = set(self.state["seen"])
        self._last_refresh = 0.0

    def persist(self):
        self.state["seen"] = self.state["seen"][-MAX_SEEN:]
        write_atomic(self.state_path, self.state)

    async def refresh_rooms(self):
        space = self.cfg["marketplace_space_id"]
        state = await self.api.state(space)
        if not any(e.get("type") == "m.room.name" and
                   e.get("content", {}).get("name") == MARKETPLACE_NAME for e in state):
            raise RuntimeError("Configured space is not named Marketplace: refusing all sends")
        children = {e["state_key"] for e in state if e.get("type") == "m.space.child"
                    and isinstance(e.get("content", {}).get("via"), list)
                    and e["content"]["via"]}
        verified = set()
        for room in sorted(children):
            try:
                if classify_marketplace_room(space, await self.api.state(room), children, room):
                    verified.add(room)
            except (urllib.error.URLError, ValueError, KeyError) as exc:
                LOG.warning("Room verification failed (%s); leaving it ineligible", type(exc).__name__)
        self.allowed_rooms = verified
        self._last_refresh = time.monotonic()
        LOG.info("Verified %d Marketplace rooms (%d excluded)", len(verified), len(children) - len(verified))

    async def detect_manual_history(self, rooms=None):
        """Read encrypted event envelopes only. Failure means the room is ineligible."""
        manually_handled = set(self.state["manual_rooms"])
        for room in self.allowed_rooms if rooms is None else rooms:
            if room in manually_handled:
                continue
            cursor = ""
            try:
                for _ in range(10):  # Up to 1,000 historical envelopes; fail closed on overflow.
                    batch = await self.api.messages(room, 100, cursor)
                    events = batch.get("chunk", [])
                    if any(e.get("type") in ("m.room.message", "m.room.encrypted")
                           and e.get("sender") in self.self_senders
                           and e.get("event_id") not in self.state["bot_echoes"] for e in events):
                        manually_handled.add(room)
                        break
                    cursor = batch.get("end", "")
                    if len(events) < 100 or not cursor:
                        break
                else:
                    manually_handled.add(room)
            except Exception:
                manually_handled.add(room)
                LOG.warning("Could not audit a room's history; suppressing replies")
        self.state["manual_rooms"] = sorted(manually_handled)
        self.persist()
        LOG.info("Conversations with previous user participation: %d", len(manually_handled))

    def seen(self, event_id: str):
        if event_id in self._seen:
            return True
        self._seen.add(event_id)
        self.state["seen"].append(event_id)
        if len(self.state["seen"]) > MAX_SEEN:
            evicted = self.state["seen"][:-MAX_SEEN]
            self.state["seen"] = self.state["seen"][-MAX_SEEN:]
            self._seen.difference_update(evicted)
        return False

    async def is_latest_inbound(self, room: str, event_id: str) -> bool:
        """Suppress replies to superseded events, except the observed quick-response prompt."""
        batch = await self.api.messages(room, 25)
        messages = [x for x in batch["chunk"] if x.get("type") in
                    ("m.room.message", "m.room.encrypted")]
        if not messages or messages[0].get("sender") in self.self_senders:
            return False
        if messages[0].get("event_id") == event_id:
            return True
        if len(messages) < 2 or messages[1].get("event_id") != event_id:
            return False
        latest, previous = messages[:2]
        if (latest.get("sender") != previous.get("sender") or
            not 0 <= latest.get("origin_server_ts", 0) - previous.get("origin_server_ts", 0) <= 15000):
            return False
        # Do not infer plaintext from encrypted envelopes. The same live client
        # must decrypt both messages, and only the exact observed prompt after
        # a bare price offer is exempt. Any uncertainty suppresses the send.
        result = await self.client.room_messages(room, limit=25)
        if not isinstance(result, RoomMessagesResponse):
            return False
        by_id = {e.event_id: e for e in result.chunk if isinstance(e, RoomMessageText)}
        prompt = by_id.get(latest["event_id"])
        offer = by_id.get(event_id)
        return bool(prompt and offer and prompt.body.strip() == QUICK_RESPONSE_PROMPT and
                    re.fullmatch(NUMERIC_OFFER_PATTERN, offer.body))

    async def handle_event(self, room: str, event):
        if (room not in self.allowed_rooms or not isinstance(event, RoomMessageText)
                or not (self.client.rooms.get(room) and self.client.rooms[room].encrypted)):
            return
        event_id = event.event_id
        if event.sender in self.self_senders:
            if event_id not in self.state["bot_echoes"]:
                manual = set(self.state["manual_rooms"])
                manual.add(room)
                self.state["manual_rooms"] = sorted(manual)
                self.persist()
            return
        if self.seen(event_id):
            return
        # Persist event IDs before eligibility checks: no accidental replay on restart.
        self.persist()
        now_ms = int(time.time() * 1000)
        if not recent_inbound(event, self.started_ms, now_ms):
            LOG.info("Skipped stale Marketplace event")
            return
        if room in self.state["manual_rooms"]:
            LOG.info("Skipped previously handled Marketplace conversation")
            return
        if event.sender.startswith("@facebook_") is False:
            return
        if getattr(event, "source", {}).get("content", {}).get("m.relates_to"):
            return
        last_ms = self.state["last_reply_ms"].get(room, 0)
        if now_ms - last_ms < self.cfg["reply_cooldown_seconds"] * 1000:
            return
        fired = set(self.state["rules_fired"].get(room, [])) if self.cfg["reply_once"] else set()
        choice = choose_reply(event.body, self.cfg["rules"], fired)
        if choice is None:
            LOG.info("Skipped Marketplace event: no unused matching rule")
            return
        rule_index, rule = choice
        if not self.cfg["send_enabled"]:
            LOG.info("Dry run: matching fresh inbound Marketplace message (no send)")
            return
        await asyncio.sleep(self.cfg["reply_delay_seconds"])
        # Space membership and the newest-message check are repeated at send time.
        if hasattr(self, "verify_live_room"):
            if not await self.verify_live_room(room):
                LOG.info("Skipped Marketplace event: membership changed")
                return
        else:
            await self.refresh_rooms()
        if (room not in self.allowed_rooms or room in self.state["manual_rooms"]
                or not (self.client.rooms.get(room) and self.client.rooms[room].encrypted)):
            return
        if not recent_inbound(event, self.started_ms, int(time.time() * 1000)):
            LOG.info("Skipped Marketplace event: expired before send")
            return
        if not await self.is_latest_inbound(room, event_id):
            LOG.info("Skipped Marketplace event: no longer latest")
            return
        attempt_id = hashlib.sha256((room + "\0" + event_id).encode()).hexdigest()[:32]
        if attempt_id in self.state["attempts"]:
            return
        # Record intent first: a network timeout must never cause an automatic duplicate.
        self.state["attempts"][attempt_id] = "started"
        self.persist()
        try:
            repaired = set()
            while True:
                try:
                    response = await self.client.room_send(
                        room_id=room, message_type="m.room.message",
                        content={"msgtype": "m.text", "body": rule["reply"]},
                        tx_id=attempt_id, ignore_unverified_devices=False,
                    )
                    break
                except OlmUnverifiedDeviceError as exc:
                    # The error is before transmission; reuse the same transaction.
                    trust = getattr(self, "trust_own_device", None)
                    device_id = getattr(exc.device, "id", None)
                    if (not trust or not device_id or device_id in repaired or
                        len(repaired) >= 16 or not await trust(exc.device)):
                        raise
                    repaired.add(device_id)
                    if not recent_inbound(event, self.started_ms, int(time.time()*1000)) or not await self.is_latest_inbound(room, event_id):
                        LOG.info("Skipped Marketplace event: changed during trust check")
                        return
        except Exception as exc:
            LOG.error("Encrypted Matrix send failed (%s); intent retained to prevent replay", type(exc).__name__)
            return
        if not isinstance(response, RoomSendResponse):
            LOG.error("Matrix did not confirm send (%s); intent retained to prevent replay", type(response).__name__)
            return
        self.state["attempts"][attempt_id] = "sent"
        self.state["bot_echoes"][response.event_id] = now_ms
        self.state["last_reply_ms"][room] = int(time.time() * 1000)
        self.state["rules_fired"].setdefault(room, []).append(rule["pattern"])
        self.persist()
        LOG.info("Sent one encrypted Marketplace reply (rule %d)", rule_index + 1)

    async def run(self, *, check_only: bool = False):
        try:
            initial = await self.client.sync(
                timeout=0,
                sync_filter={"room": {"timeline": {"limit": 0}},
                             "presence": {"types": []}},
                set_presence="offline",
            )
            if not isinstance(initial, SyncResponse):
                raise RuntimeError(f"Matrix initial sync failed: {type(initial).__name__}")
            await self.refresh_rooms()
            self.started_ms = int(time.time() * 1000)
            if check_only:
                from nio import RoomMessagesResponse
                probe = next((room for room in sorted(self.allowed_rooms) if
                              self.client.rooms.get(room) and self.client.rooms[room].encrypted), None)
                decrypted = 0
                if probe:
                    response = await self.client.room_messages(probe, limit=50)
                    if isinstance(response, RoomMessagesResponse):
                        decrypted = sum(isinstance(evt, RoomMessageText) for evt in response.chunk)
                print(f"Marketplace rooms: {len(self.allowed_rooms)}; encrypted: "
                      f"{sum(bool(self.client.rooms.get(room) and self.client.rooms[room].encrypted) for room in self.allowed_rooms)}; "
                      f"sample-decrypted: {decrypted}; no messages sent")
                return
            await self.detect_manual_history()
            LOG.info("Fresh sync anchor ready. Sending %s. No historical messages will be processed.",
                     "enabled" if self.cfg["send_enabled"] else "disabled")
            cursor = initial.next_batch
            while True:
                result = await self.client.sync(timeout=30_000, since=cursor,
                                                set_presence="offline")
                if not isinstance(result, SyncResponse):
                    raise RuntimeError(f"Matrix sync failed: {type(result).__name__}")
                cursor = result.next_batch
                if time.monotonic() - self._last_refresh >= self.cfg["refresh_interval_seconds"]:
                    await self.refresh_rooms()
                for room, item in result.rooms.join.items():
                    if item.timeline.limited:
                        LOG.warning("Matrix timeline gap; skipping entire room batch")
                        continue
                    for event in item.timeline.events:
                        if room not in self.allowed_rooms:
                            # A new Marketplace room may appear in the same batch as the
                            # space-child event. Refresh first, but never fetch backlog.
                            if isinstance(event, RoomMessageText):
                                await self.refresh_rooms()
                        await self.handle_event(room, event)
        finally:
            await self.client.close()


class LiveReplies:
    """Use the one live Matrix MCP client; never open another crypto store or sync."""
    def __init__(self, client, config, *, config_path=CONFIG_PATH, state_path=STATE_PATH, trust_own_device=None):
        cfg = load_config(config_path)
        env = {"MATRIX_USER_ID": config.matrix_user_id,
               "MATRIX_HOMESERVER_URL": config.matrix_homeserver_url,
               "MATRIX_ACCESS_TOKEN": config.matrix_access_token}
        self.bot = Bot(cfg, env, state_path, client=client)
        self.bot.trust_own_device = trust_own_device
        self.bot.started_ms = int(time.time() * 1000)
        self.tasks = {}
        self.locks = {}
        self.audited = set()
        self.verify_lock = asyncio.Lock()
        self.recovery = None
        self.bot.verify_live_room = self.verify
        LOG.info("Marketplace live event handler ready; sending %s; no historical replay",
                 "enabled" if cfg["send_enabled"] else "disabled")

    def offer(self, room, event):
        # Called only from live sync callbacks, not initial sync or backfill.
        if not isinstance(event, (RoomMessageText, MegolmEvent)):
            return
        now = int(time.time()*1000)
        if not (max(self.bot.started_ms, now-MAX_MESSAGE_AGE_MS) <= event.server_timestamp <= now+15000):
            return
        if not room.encrypted or not (event.sender.startswith("@facebook_") or
                                      event.sender in self.bot.self_senders):
            return
        if event.event_id in self.tasks or event.event_id in self.bot._seen:
            return
        task = asyncio.create_task(self.process(room.room_id, event))
        self.tasks[event.event_id] = task
        task.add_done_callback(lambda t: self.tasks.pop(event.event_id, None))

    async def close(self):
        tasks = list(self.tasks.values())
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)

    async def verify(self, room):
        # New bridge rooms can be linked to the space after the first event.
        async with self.verify_lock:
            space = self.bot.cfg["marketplace_space_id"]
            state = await self.bot.api.state(space)
            if not any(e.get("type") == "m.room.name" and
                       e.get("content", {}).get("name") == MARKETPLACE_NAME for e in state):
                return False
            children = {e["state_key"] for e in state if e.get("type") == "m.space.child"
                        and e.get("content", {}).get("via")}
            if room not in children:
                return False
            valid = classify_marketplace_room(space, await self.bot.api.state(room), children, room)
            if valid:
                self.bot.allowed_rooms.add(room)
            return valid

    def recover_backup_session(self, event):
        # Read the existing verified server backup with the configured recovery key.
        # Never create a new Matrix client or log key material.
        from urllib.parse import quote
        import vodozemac
        script = HOME / "matrix-nio-mcp/scripts/sync_matrix_key_backup.py"
        if self.recovery is None:
            spec = importlib.util.spec_from_file_location("marketplace_key_backup", script)
            helper = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(helper)
            self.recovery = helper
        helper = self.recovery
        if helper.KEY_FILE.stat().st_mode & 0o077:
            raise PermissionError("Recovery key file is not private")
        decryptor = vodozemac.PkDecryption.from_key(vodozemac.Curve25519SecretKey.from_bytes(
            helper.decode_recovery_key(helper.KEY_FILE.read_text())))
        version = self.bot.api.get("room_keys/version")
        if (version["algorithm"] != "m.megolm_backup.v1.curve25519-aes-sha2" or
            decryptor.public_key.to_base64() != version["auth_data"]["public_key"]):
            raise ValueError("Backup identity mismatch")
        data = self.bot.api.get("room_keys/keys/" + quote(event.room_id, safe="") + "/" +
                                quote(event.session_id, safe="") + "?version=" +
                                quote(str(version["version"]), safe=""))
        record = helper.decrypt_record(decryptor, data, event.room_id, event.session_id)
        from nio.crypto import InboundGroupSession
        if record["sender_key"] != event.sender_key:
            raise ValueError("Backup sender mismatch")
        session = InboundGroupSession.import_session(record["session_key"],
            record["sender_claimed_keys"]["ed25519"], record["sender_key"],
            record["room_id"], record["forwarding_curve25519_key_chain"])
        if session.id != event.session_id:
            raise ValueError("Backup session mismatch")
        return session

    async def decrypt(self, event):
        try:
            return self.bot.client.decrypt_event(event)
        except Exception:
            pass
        try:
            session = await asyncio.to_thread(self.recover_backup_session, event)
            # Mutate the existing in-memory/store pair on its own event loop.
            if self.bot.client.olm.inbound_group_store.add(session):
                self.bot.client.store.save_inbound_group_session(session)
            return self.bot.client.decrypt_event(event)
        except Exception as exc:
            LOG.debug("Marketplace key not yet available (%s)", type(exc).__name__)
            return None

    async def process(self, room, event):
        try:
            deadline = event.server_timestamp + MAX_MESSAGE_AGE_MS
            # Space membership is checked before any recovery work or reply.
            # Retry only fresh events and only for newly joining rooms.
            while int(time.time()*1000) < deadline:
                try:
                    if await self.verify(room):
                        break
                except Exception as exc:
                    LOG.debug("Marketplace membership not yet verified (%s)", type(exc).__name__)
                # Non-Marketplace Facebook messages should not trigger prolonged polling.
                # A bridge-created room can be linked shortly after first delivery.
                if int(time.time()*1000) - event.server_timestamp > 15000:
                    return
                await asyncio.sleep(3)
            else:
                return
            original = event
            if isinstance(event, MegolmEvent):
                LOG.info("Fresh Marketplace message awaiting decryption")
                while int(time.time()*1000) < deadline:
                    event = await self.decrypt(original)
                    if isinstance(event, RoomMessageText):
                        LOG.info("Recovered fresh Marketplace message")
                        break
                    await asyncio.sleep(5)
                else:
                    LOG.warning("Skipped Marketplace event: key unavailable before expiry")
                    return
            # Serialize per conversation; final raw-history and latest-message checks
            # guard against manual replies, multiple events and timeline gaps.
            lock = self.locks.setdefault(room, asyncio.Lock())
            async with lock:
                if room not in self.audited:
                    await self.bot.detect_manual_history({room})
                    self.audited.add(room)
                await self.bot.handle_event(room, event)
        except Exception as exc:
            LOG.warning("Marketplace event failed closed (%s)", type(exc).__name__)


def main():
    raise SystemExit("Standalone client retired; use Matrix MCP live event handler and logs")


if __name__ == "__main__":
    main()
