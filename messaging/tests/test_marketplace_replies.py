import importlib.util
import json
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest.mock import patch

SCRIPT = Path(__file__).resolve().parents[1] / "marketplace-replies.py"
spec = importlib.util.spec_from_file_location("marketplace_replies", SCRIPT)
module = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = module
spec.loader.exec_module(module)

class MarketplaceRepliesTests(unittest.TestCase):
    def setUp(self):
        self.space = "!marketplace:example.org"
        self.room = "!room:example.org"
        self.meta = [
            {"type": "m.space.parent", "state_key": self.space},
            {"type": "m.bridge", "content": {"protocol": {"id": "facebookgo"}, "channel": {"id": "123456789"}}}
        ]

    def test_authoritative_marketplace_only(self):
        f = module.classify_marketplace_room
        self.assertTrue(f(self.space, self.meta, {self.room}, self.room))
        self.assertFalse(f(self.space, self.meta, set(), self.room))
        self.assertFalse(f(self.space, self.meta[1:], {self.room}, self.room))
        self.assertFalse(f(self.space, self.meta[:1], {self.room}, self.room))
        bad = [{"type": "m.space.parent", "state_key": self.space},
               {"type": "m.bridge", "content": {"protocol": {"id": "instagramgo"}, "channel": {"id": "123"}}}]
        self.assertFalse(f(self.space, bad, {self.room}, self.room))

    def test_only_new_events_eligible(self):
        class Fake:
            server_timestamp = 1_000_005
        with patch.object(module, "RoomMessageText", Fake):
            self.assertTrue(module.recent_inbound(Fake(), 1_000_000, 1_000_010))
            self.assertFalse(module.recent_inbound(Fake(), 1_000_006, 1_000_010))
            self.assertFalse(module.recent_inbound(Fake(), 1_000_000, 1_200_010))

    def test_rules_order_reply_once(self):
        rules = [{"pattern": "(?i)avail", "reply": "yes"}, {"pattern": "(?i)price", "reply": "firm"}]
        self.assertEqual(module.choose_reply("available price?", rules, set())[0], 0)
        self.assertEqual(module.choose_reply("available price?", rules, {rules[0]["pattern"]})[0], 1)
        self.assertIsNone(module.choose_reply("available", rules, {rules[0]["pattern"]}))

    def test_atomic_private_state(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "s" / "state.json"
            module.write_atomic(path, {"hello": "state"})
            self.assertEqual(json.loads(path.read_text()), {"hello": "state"})
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_fail_closed_config(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps({"marketplace_space_id": self.space, "rules": [],
                                        "send_enabled": False, "self_senders": []}))
            with self.assertRaises(ValueError):
                module.load_config(path)

    def test_initial_sync_never_processes_history(self):
        import inspect
        source = inspect.getsource(module.Bot.run)
        self.assertIn('timeline": {"limit": 0}', source)
        self.assertIn("cursor = initial.next_batch", source)
        self.assertNotIn("initial.rooms.join", source)


class ReplySafetyTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        from unittest.mock import AsyncMock, Mock
        self.room = "!marketplace:example.org"
        self.bot = object.__new__(module.Bot)
        self.bot.allowed_rooms = {self.room}
        self.bot.client = types.SimpleNamespace(
            rooms={self.room: types.SimpleNamespace(encrypted=True)},
            room_send=AsyncMock(),
        )
        self.bot.state = {"manual_rooms": [], "rules_fired": {}, "last_reply_ms": {},
                          "attempts": {}, "seen": [], "bot_echoes": {}}
        self.bot._seen = set()
        self.bot.self_senders = {"@self:example.org"}
        self.bot.cfg = {"rules": [{"pattern": "(?i)available", "reply": "Yes"}],
                        "reply_once": True, "reply_cooldown_seconds": 300,
                        "reply_delay_seconds": 0, "send_enabled": True}
        self.bot.started_ms = 1_000_000
        self.bot.persist = Mock()
        self.bot.refresh_rooms = AsyncMock()
        self.bot.is_latest_inbound = AsyncMock(return_value=True)

    def evt(self, *, stamp=1_000_005, sender="@facebook_123:example.org"):
        return types.SimpleNamespace(event_id="$fresh", server_timestamp=stamp,
                                     sender=sender, body="Is this available?", source={})

    async def dispatch(self, event):
        with patch.object(module, "RoomMessageText", type(event)):
            with patch.object(module.time, "time", return_value=1_000.010):
                await self.bot.handle_event(self.room, event)

    async def test_old_event_never_sends(self):
        await self.dispatch(self.evt(stamp=900_000))
        self.bot.client.room_send.assert_not_awaited()

    async def test_manual_participation_never_sends(self):
        self.bot.state["manual_rooms"].append(self.room)
        await self.dispatch(self.evt())
        self.bot.client.room_send.assert_not_awaited()

    async def test_plaintext_room_never_sends(self):
        self.bot.client.rooms[self.room].encrypted = False
        await self.dispatch(self.evt())
        self.bot.client.room_send.assert_not_awaited()

    async def test_latest_message_changed_no_send(self):
        self.bot.is_latest_inbound.return_value = False
        await self.dispatch(self.evt())
        self.bot.client.room_send.assert_not_awaited()

    async def test_dry_run_never_sends(self):
        self.bot.cfg["send_enabled"] = False
        await self.dispatch(self.evt())
        self.bot.client.room_send.assert_not_awaited()
        self.assertEqual(self.bot.state["attempts"], {})

    async def test_self_message_locks_room(self):
        await self.dispatch(self.evt(sender="@self:example.org"))
        self.assertIn(self.room, self.bot.state["manual_rooms"])
        self.bot.client.room_send.assert_not_awaited()

    async def test_unknown_sender_never_sends(self):
        await self.dispatch(self.evt(sender="@instagram_123:example.org"))
        self.bot.client.room_send.assert_not_awaited()

    async def test_successful_send_is_deduplicated(self):
        from unittest.mock import MagicMock
        response = MagicMock()
        response.event_id = "$bot-reply"
        self.bot.client.room_send.return_value = response
        with patch.object(module, "RoomSendResponse", type(response)):
            await self.dispatch(self.evt())
            self.assertEqual(self.bot.client.room_send.await_count, 1)
            self.assertEqual(list(self.bot.state["attempts"].values()), ["sent"])
            await self.dispatch(self.evt())
            self.assertEqual(self.bot.client.room_send.await_count, 1)

class LiveRepliesTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        from unittest.mock import AsyncMock, Mock
        self.handler = object.__new__(module.LiveReplies)
        self.handler.bot = types.SimpleNamespace(
            started_ms=1_000_000, self_senders={"@self:example.org"}, _seen=set(),
            detect_manual_history=AsyncMock(), handle_event=AsyncMock())
        self.handler.tasks = {}
        self.handler.locks = {}
        self.handler.audited = set()
        self.handler.verify = AsyncMock(return_value=True)
        self.handler.decrypt = AsyncMock()
        self.room = types.SimpleNamespace(room_id="!new:example.org", encrypted=True)

    def evt(self, event_id="$new", stamp=1_000_005):
        return types.SimpleNamespace(event_id=event_id, server_timestamp=stamp,
            sender="@facebook_123:example.org", body="Is this available?")

    async def test_live_only_and_dedup(self):
        event = self.evt()
        with patch.object(module, "RoomMessageText", type(event)), patch.object(module.time, "time", return_value=1_000.010):
            self.handler.offer(self.room, self.evt("$old", 999_999))
            self.handler.offer(self.room, event)
            self.handler.offer(self.room, event)
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.handler.bot.handle_event.assert_awaited_once_with(self.room.room_id, event)
        self.handler.bot.detect_manual_history.assert_awaited_once_with({self.room.room_id})

    async def test_delayed_encrypted_event_recovered(self):
        class Encrypted:
            event_id = "$enc"
            server_timestamp = 1_000_005
            sender = "@facebook_123:example.org"
        event = self.evt("$enc")
        self.handler.decrypt.side_effect = [None, event]
        from unittest.mock import AsyncMock
        with patch.object(module, "RoomMessageText", type(event)), patch.object(module, "MegolmEvent", Encrypted), patch.object(module.time, "time", return_value=1_000.010), patch.object(module.asyncio, "sleep", AsyncMock()):
            self.handler.offer(self.room, Encrypted())
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.assertEqual(self.handler.decrypt.await_count, 2)
        self.handler.bot.handle_event.assert_awaited_once_with(self.room.room_id, event)

    async def test_non_marketplace_never_replies(self):
        self.handler.verify.return_value = False
        event = self.evt(stamp=1_000_005)
        with patch.object(module, "RoomMessageText", type(event)), patch.object(module.time, "time", return_value=1_020.0):
            self.handler.offer(self.room, event)
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.handler.bot.handle_event.assert_not_awaited()

class NumericOfferTests(unittest.IsolatedAsyncioTestCase):
    async def test_numeric_offer_and_exact_prompt(self):
        from unittest.mock import AsyncMock
        self.assertTrue(module.re.fullmatch(module.NUMERIC_OFFER_PATTERN, "40"))
        self.assertTrue(module.re.fullmatch(module.NUMERIC_OFFER_PATTERN, "$40 NZD"))
        self.assertFalse(module.re.fullmatch(module.NUMERIC_OFFER_PATTERN, "40 minutes away"))
        bot = object.__new__(module.Bot)
        bot.self_senders = {"@self:x"}
        latest = {"type": "m.room.encrypted", "event_id": "$prompt",
                  "sender": "@facebook_buyer:x", "origin_server_ts": 10005}
        previous = {"type": "m.room.encrypted", "event_id": "$offer",
                    "sender": "@facebook_buyer:x", "origin_server_ts": 10000}
        bot.api = types.SimpleNamespace(messages=AsyncMock(return_value={"chunk": [latest, previous]}))
        class Text:
            def __init__(self, event_id, body):
                self.event_id, self.body = event_id, body
        class Response:
            chunk = [Text("$prompt", "Send a quick response"), Text("$offer", "40")]
        bot.client = types.SimpleNamespace(room_messages=AsyncMock(return_value=Response()))
        with patch.object(module, "RoomMessagesResponse", Response), patch.object(module, "RoomMessageText", Text):
            self.assertTrue(await bot.is_latest_inbound("!room:x", "$offer"))
            Response.chunk[0].body = "Actually, no thanks"
            self.assertFalse(await bot.is_latest_inbound("!room:x", "$offer"))
            Response.chunk[0].body = "Send a quick response"
            latest["sender"] = "@self:x"
            self.assertFalse(await bot.is_latest_inbound("!room:x", "$offer"))

if __name__ == "__main__":
    unittest.main()
