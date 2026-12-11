import importlib.util
import io
import json
import sys
import tempfile
import types
import unittest
import unittest.mock
from pathlib import Path
from typing import Any, ClassVar
from unittest.mock import patch

SCRIPT = Path(__file__).resolve().parents[1] / "marketplace-replies.py"
spec = importlib.util.spec_from_file_location("marketplace_replies", SCRIPT)
assert spec is not None and spec.loader is not None
module = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = module
spec.loader.exec_module(module)


class MarketplaceRepliesTests(unittest.TestCase):
    def setUp(self):
        self.space = "!marketplace:example.org"
        self.room = "!room:example.org"
        self.meta: list[dict[str, Any]] = [
            {"type": "m.space.parent", "state_key": self.space},
            {"type": "m.bridge", "content": {"protocol": {"id": "facebookgo"}, "channel": {"id": "123456789"}}},
        ]

    def test_authoritative_marketplace_only(self):
        f = module.classify_marketplace_room
        self.assertTrue(f(self.space, self.meta, {self.room}, self.room))
        self.assertFalse(f(self.space, self.meta, set(), self.room))
        self.assertFalse(f(self.space, self.meta[1:], {self.room}, self.room))
        self.assertFalse(f(self.space, self.meta[:1], {self.room}, self.room))
        bad = [
            {"type": "m.space.parent", "state_key": self.space},
            {"type": "m.bridge", "content": {"protocol": {"id": "instagramgo"}, "channel": {"id": "123"}}},
        ]
        self.assertFalse(f(self.space, bad, {self.room}, self.room))

    def test_bridge_listing_name_ignores_mutable_room_name(self):
        self.meta[1]["content"]["channel"]["displayname"] = "Buyer · SSD"
        self.meta.append({"type": "m.room.name", "content": {"name": "Renamed"}})
        self.assertEqual(module.bridge_listing_name(self.meta), "Buyer · SSD")
        self.meta.append(
            {
                "type": "m.bridge",
                "content": {"protocol": {"id": "facebookgo"}, "channel": {"id": "2", "displayname": "Buyer · Other"}},
            }
        )
        self.assertEqual(module.bridge_listing_name(self.meta), "")

    def test_only_new_events_eligible(self):
        class Fake:
            server_timestamp = 1_000_005

        with patch.object(module, "RoomMessageText", Fake):
            self.assertTrue(module.recent_inbound(Fake(), 1_000_000, 1_000_010))
            self.assertFalse(module.recent_inbound(Fake(), 1_000_006, 1_000_010))
            self.assertFalse(module.recent_inbound(Fake(), 1_000_000, 1_200_010))

    def test_slow_inference_completion_does_not_widen_live_admission(self):
        class Fake:
            server_timestamp = 1_000_005

        with patch.object(module, "RoomMessageText", Fake):
            event = Fake()
            finished = event.server_timestamp + 472_000
            self.assertFalse(module.recent_inbound(event, 1_000_000, finished))
            age = module.reply_age_ms({"glide_timeout_seconds": 1800})
            self.assertTrue(module.recent_inbound(event, 1_000_000, finished, max_age_ms=age))
            self.assertFalse(module.recent_inbound(event, 1_000_006, finished, max_age_ms=age))
            self.assertFalse(module.recent_inbound(event, 1_000_000, event.server_timestamp + age + 1, max_age_ms=age))

    def test_slow_machine_timeout_config(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            cfg = {"marketplace_space_id": self.space, "send_enabled": False, "self_senders": ["@self:x"]}
            path.write_text(json.dumps(cfg))
            self.assertEqual(module.load_config(path)["glide_timeout_seconds"], 1800)
            for value in (1800, 3600):
                path.write_text(json.dumps(dict(cfg, glide_timeout_seconds=value)))
                self.assertEqual(module.load_config(path)["glide_timeout_seconds"], value)
            path.write_text(json.dumps(dict(cfg, glide_timeout_seconds=3601)))
            with self.assertRaises(ValueError):
                module.load_config(path)

    def test_contextual_choices_and_listing_price(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "listings.json"
            path.write_text(
                json.dumps(
                    {
                        "fetched_at": 1000,
                        "listings": {
                            "SSD": {"price_nzd": 75, "available": True},
                            "Sold": {"price_nzd": 5, "available": False},
                        },
                    }
                )
            )
            self.assertEqual(module.listing_info("Ivana · SSD", path=path, now=1100), (75, True))
            self.assertEqual(module.listing_info("Ivana · Other", path=path, now=1100), (None, None))
            self.assertEqual(module.listing_info("Ivana · SSD", path=path, now=9000), (None, None))
            self.assertEqual(module.listing_info("Ivana · Sold", path=path, now=1100), (5, False))
            self.assertNotIn("availability", module.reply_candidates(None, None))
            self.assertEqual(set(module.reply_candidates(5, False)), {"no_reply"})
        options = module.reply_candidates(75)
        self.assertEqual(options["decline_offer"], "Thanks for the offer! I'm sticking with $75 for now.")
        self.assertNotIn("$50", options["decline_offer"])
        self.assertEqual(module.reply_candidates(None, None), {"no_reply": ""})
        request = module.glide_request("Ivana · SSD", [], "Ivana offered you NZ$50", options)
        self.assertEqual(request["state"]["latest_buyer_message"], "Ivana offered you NZ$50")
        for key, confidence, expected in [
            ("decline_offer", 0.9, ("decline_offer", options["decline_offer"])),
            ("no_reply", 0.99, None),
            ("decline_offer", 0.2, None),
            ("invalid", 0.99, None),
        ]:
            self.assertEqual(
                module.selected_reply({"answers": {"reply": {"choice": key, "confidence": confidence}}}, options, 0.55),
                expected,
            )

    def test_pickup_and_reply_text_come_from_config(self):
        self.assertNotIn("pickup", module.reply_candidates(75))
        self.assertNotIn("delivery", module.reply_candidates(75))
        cfg = {"pickup_location": "Testville", "replies": {"hold": "Not holding, sorry. {listed}"}}
        options = module.reply_candidates(75, True, cfg)
        self.assertEqual(options["pickup"], "Pickup is in Testville.")
        self.assertEqual(options["hold"], "Not holding, sorry. $75")
        request = module.glide_request("Buyer · SSD", [], "Where?", options, pickup_location="Testville")
        self.assertIn("Pickup is in Testville", request["questions"]["reply"]["instructions"])
        custom = module.glide_request("Buyer · SSD", [], "Hi", options, policy=["Bank transfer only."])
        text = custom["questions"]["reply"]["instructions"]
        self.assertIn("Bank transfer only.", text)
        self.assertNotIn("Cash on pickup", text)
        bare = module.glide_request("Buyer · SSD", [], "Where?", module.reply_candidates(75))
        self.assertIn("pickup location is not stated", bare["questions"]["reply"]["instructions"].lower())

    def test_config_rejects_bad_reply_overrides(self):
        base = {"marketplace_space_id": "!a:b", "send_enabled": False, "self_senders": ["@x:b"]}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "config.json"
            for extra in (
                {"replies": {"bogus": "x"}},
                {"replies": {"hold": "{nope}"}},
                {"replies": {"no_reply": "x"}},
                {"pickup_location": 5},
            ):
                path.write_text(json.dumps(dict(base, **extra)))
                with self.assertRaises((ValueError, TypeError, KeyError)):
                    module.load_config(path)

    def test_pickup_address_comes_from_config(self):
        self.assertEqual(module.pickup_address_message({}, 75), "")
        cfg = {"pickup_address": " 1 Test St ", "pickup_address_message": "See you at {address}, {listed} cash."}
        self.assertEqual(module.pickup_address_message(cfg, 75), "See you at 1 Test St, $75 cash.")
        base = {"marketplace_space_id": "!a:b", "send_enabled": False, "self_senders": ["@x:b"]}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "config.json"
            path.write_text(json.dumps(dict(base, pickup_address="1 Test St")))
            self.assertIn("{address}", module.load_config(path)["pickup_address_message"])
            for extra in (
                {"pickup_address": 5},
                {"pickup_address_message": "No placeholder"},
                {"pickup_address_message": "{address} {nope}"},
            ):
                path.write_text(json.dumps(dict(base, **extra)))
                with self.assertRaises((ValueError, TypeError, KeyError)):
                    module.load_config(path)

    def test_condition_reply_only_when_configured_and_available(self):
        cfg = {"replies": {"condition": "It works fine, no problems."}}
        self.assertNotIn("condition", module.reply_candidates(599))
        options = module.reply_candidates(599, True, cfg)
        self.assertEqual(options["condition"], "It works fine, no problems.")
        self.assertNotIn("condition", module.reply_candidates(599, False, cfg))
        self.assertNotIn("condition", module.reply_candidates(None, None, cfg))
        request = module.glide_request("Buyer · Laptop", [], "Is there any problem ?", options)
        reply = request["questions"]["reply"]
        self.assertEqual(reply["criteria"]["condition"], options["condition"])
        self.assertIn("choose condition", reply["instructions"])
        plain = module.glide_request("Buyer · Laptop", [], "Hi", module.reply_candidates(599))
        self.assertNotIn("choose condition", plain["questions"]["reply"]["instructions"])

    def test_availability_answered_despite_unanswerable_addendum(self):
        msg = "Hi, is this available? Windows can be installed"
        options = module.reply_candidates(599, True, {"replies": {"condition": "Works fine."}})
        text = module.glide_request("Buyer · Laptop", [], msg, options)["questions"]["reply"]["instructions"]
        self.assertIn("choose availability even if", text)
        self.assertIn("Ignore that addendum", text)
        self.assertIn("not already confirmed availability", text)
        self.assertIn("choose condition instead", text)
        self.assertIn("Apart from that availability rule", text)
        plain = module.glide_request("Buyer · Laptop", [], "Is it working?", module.reply_candidates(599))
        self.assertNotIn("choose condition instead", plain["questions"]["reply"]["instructions"])
        unknown = module.glide_request("Buyer · Laptop", [], msg, module.reply_candidates(599, None))
        self.assertNotIn("choose availability", unknown["questions"]["reply"]["instructions"])

    def test_currency_symbol_in_handover_message(self):
        self.assertIn("£50", module.handover_message("!r:s", "$e", "Item", 50, "ok", "£"))
        self.assertIn("$50", module.handover_message("!r:s", "$e", "Item", 50, "ok"))

    def test_handover_decision_is_independent(self):
        request = module.glide_request(
            "Buyer · SSD", [], "Can I collect tomorrow?", module.reply_candidates(75), price=75
        )
        self.assertEqual(request["state"]["verified_price_nzd"], 75)
        self.assertEqual(set(request["questions"]), {"reply", "handover"})
        for choice, confidence, expected in [
            ("notify", 0.9, True),
            ("quiet", 0.99, False),
            ("notify", 0.5, False),
            ("notify", True, False),
        ]:
            self.assertEqual(
                module.selected_handover({"answers": {"handover": {"choice": choice, "confidence": confidence}}}, 0.75),
                expected,
            )
        self.assertFalse(module.selected_handover({}, 0.75))

    def test_atomic_private_state(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "s" / "state.json"
            module.write_atomic(path, {"hello": "state"})
            self.assertEqual(json.loads(path.read_text()), {"hello": "state"})
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_fail_closed_config(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps({"marketplace_space_id": self.space, "send_enabled": False, "self_senders": []}))
            with self.assertRaises(ValueError):
                module.load_config(path)


class ReplySafetyTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        from unittest.mock import AsyncMock, Mock

        self.room = "!marketplace:example.org"
        self.bot = object.__new__(module.Bot)
        self.bot.allowed_rooms = {self.room}
        self.bot.listing_for_room = lambda room: (75, True)
        self.bot.client = types.SimpleNamespace(
            rooms={self.room: types.SimpleNamespace(encrypted=True)},
            room_send=AsyncMock(),
        )
        self.bot.state = {"manual_rooms": [], "last_reply_ms": {}, "attempts": {}, "seen": [], "bot_echoes": {}}
        self.bot._seen = set()
        self.bot.self_senders = {"@self:example.org"}
        self.bot.cfg = {
            "reply_once": True,
            "reply_cooldown_seconds": 300,
            "reply_delay_seconds": 0,
            "send_enabled": True,
        }
        self.bot.started_ms = 1_000_000
        self.bot.persist = Mock()
        self.bot.refresh_rooms = AsyncMock()
        self.bot.is_latest_inbound = AsyncMock(return_value=True)
        self.bot.adjudicate = AsyncMock(return_value=("availability", "Yes"))

    def evt(self, *, stamp=1_000_005, sender="@facebook_123:example.org"):
        return types.SimpleNamespace(
            event_id="$fresh", server_timestamp=stamp, sender=sender, body="Is this available?", source={}
        )

    async def dispatch(self, event):
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module.time, "time", return_value=1_000.010),
        ):
            await self.bot.handle_event(self.room, event)

    async def test_handover_pings_in_buyer_chat_only_once(self):
        self.bot.cfg["handover_room_id"] = "!alerts:example.org"
        self.bot.user_id = "@self:example.org"
        self.bot.api = None
        self.bot.bridge_listing_names = {self.room: "Buyer · SSD"}
        self.bot.adjudicate.return_value = ("handover", "")
        with (
            patch.object(module, "send_buyer_ready_ping", return_value="$ping") as ping,
            patch.object(module, "send_handover_notification") as fallback,
        ):
            await self.dispatch(self.evt())
            await self.dispatch(self.evt())
            ping.assert_called_once()
            self.assertEqual(ping.call_args.args[1], self.room)
            self.assertEqual(ping.call_args.args[3], "$fresh")
            self.assertEqual(ping.call_args.args[5], 75)
            fallback.assert_not_called()
            self.assertEqual(self.bot.state["handovers"][self.room]["notification_event_id"], "$ping")
            self.bot.client.room_send.assert_not_awaited()

    async def test_manual_room_can_alert_but_never_auto_reply(self):
        self.bot.cfg["handover_room_id"] = "!alerts:example.org"
        self.bot.state["manual_rooms"].append(self.room)
        self.bot.user_id = "@self:example.org"
        self.bot.api = None
        self.bot.bridge_listing_names = {self.room: "Buyer · SSD"}
        self.bot.adjudicate.return_value = ("handover", "")
        with patch.object(module, "send_buyer_ready_ping", return_value="$alert") as send:
            await self.dispatch(self.evt())
            send.assert_called_once()
            self.bot.client.room_send.assert_not_awaited()

    async def test_failed_handover_delivery_reuses_transaction(self):
        self.bot.cfg["handover_room_id"] = "!alerts:example.org"
        self.bot.user_id = "@self:example.org"
        self.bot.api = None
        self.bot.bridge_listing_names = {self.room: "Buyer · SSD"}
        with (
            patch.object(module, "send_buyer_ready_ping", side_effect=OSError()),
            patch.object(module, "send_handover_notification", side_effect=[OSError(), "$alert"]) as send,
        ):
            with self.assertRaises(OSError):
                await self.bot.queue_handover(self.room, self.evt())
            await self.bot.deliver_handover(self.room)
            self.assertEqual(send.call_args_list[0], send.call_args_list[1])
            self.assertEqual(self.bot.state["handovers"][self.room]["notification_event_id"], "$alert")

    def ready_buyer(self, address="2/26 Example Road, Testville"):
        from unittest.mock import MagicMock

        self.bot.cfg["handover_room_id"] = "!alerts:example.org"
        self.bot.cfg["pickup_address"] = address
        self.bot.user_id = "@self:example.org"
        self.bot.api = None
        self.bot.bridge_listing_names = {self.room: "Buyer · SSD"}
        self.bot.adjudicate.return_value = ("handover", "")
        response = MagicMock()
        response.event_id = "$address"
        self.bot.client.room_send.return_value = response
        return response

    async def test_ready_buyer_gets_configured_address_before_seller_ping(self):
        response = self.ready_buyer()
        order = []
        self.bot.client.room_send.side_effect = lambda **kw: order.append("address") or response

        def ping(*args):
            order.append("ping")
            return "$ping"

        with (
            patch.object(module, "RoomSendResponse", type(response)),
            patch.object(module, "send_buyer_ready_ping", side_effect=ping) as sent_ping,
        ):
            await self.dispatch(self.evt())
            await self.dispatch(self.evt())
            await self.bot.deliver_handover(self.room)
        self.assertEqual(order, ["address", "ping"])
        body = self.bot.client.room_send.call_args.kwargs["content"]["body"]
        self.assertEqual(body, "Great! The pickup address is 2/26 Example Road, Testville.")
        self.assertIs(sent_ping.call_args.args[7], True)
        record = self.bot.state["handovers"][self.room]
        self.assertEqual(record["address"], "sent")
        self.assertIn("$address", self.bot.state["bot_echoes"])

    async def test_failed_address_send_is_never_retried_and_seller_is_told(self):
        self.ready_buyer()
        self.bot.client.room_send.side_effect = OSError()
        with patch.object(module, "send_buyer_ready_ping", side_effect=[OSError(), "$ping"]) as ping:
            with patch.object(module, "send_handover_notification", side_effect=OSError()) as fallback:
                with self.assertRaises(OSError):
                    await self.bot.queue_handover(self.room, self.evt())
            self.assertIn("NOT sent", fallback.call_args.args[3])
            await self.bot.deliver_handover(self.room)
        self.bot.client.room_send.assert_awaited_once()
        self.assertIs(ping.call_args.args[7], False)
        self.assertEqual(self.bot.state["handovers"][self.room]["address"], "failed")

    async def test_address_skipped_in_manual_rooms_unconfigured_or_old_records(self):
        self.ready_buyer()
        self.bot.state["manual_rooms"].append(self.room)
        with patch.object(module, "send_buyer_ready_ping", return_value="$ping") as ping:
            await self.dispatch(self.evt())
            self.assertIsNone(ping.call_args.args[7])
        self.bot.state["manual_rooms"].clear()
        self.bot.state["handovers"] = {self.room: {"txn": "t", "event_id": "$fresh", "price": 75, "body": "b"}}
        with patch.object(module, "send_buyer_ready_ping", return_value="$ping"):
            await self.bot.deliver_handover(self.room)
        self.bot.state["handovers"] = {}
        self.ready_buyer(address="")
        event = self.evt()
        event.event_id = "$later"
        with patch.object(module, "send_buyer_ready_ping", return_value="$ping"):
            await self.dispatch(event)
        self.bot.client.room_send.assert_not_awaited()

    async def test_inactive_listing_never_adjudicates(self):
        for available in (False, None):
            self.bot.listing_for_room = lambda room, available=available: (5, available)
            await self.dispatch(self.evt())
        self.bot.adjudicate.assert_not_awaited()
        self.bot.client.room_send.assert_not_awaited()
        self.assertEqual(self.bot.state["seen"], [])

    async def test_listing_becomes_inactive_during_inference(self):
        async def adjudicate(room, event):
            self.bot.listing_for_room = lambda room: (5, False)
            return "availability", "Yes"

        self.bot.adjudicate.side_effect = adjudicate
        await self.dispatch(self.evt())
        self.bot.client.room_send.assert_not_awaited()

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

    async def test_explicit_dry_run_never_mutates_state_or_sends(self):
        import copy

        event = self.evt()
        before = copy.deepcopy(self.bot.state)
        with patch.object(module, "RoomMessageText", type(event)):
            result = await self.bot.handle_event(self.room, event, replay=True, dry_run=True)
        self.assertEqual(result, {"status": "would_reply", "choice": "availability", "body": "Yes"})
        self.assertEqual(self.bot.state, before)
        self.bot.persist.assert_not_called()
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

    async def test_glide_declines_offer_with_listing_price_once(self):
        from unittest.mock import MagicMock

        event = self.evt()
        event.body = "Ivana offered you NZ$50"
        reply = module.reply_candidates(75)["decline_offer"]
        self.bot.adjudicate.return_value = ("decline_offer", reply)
        response = MagicMock()
        response.event_id = "$bot-reply"
        self.bot.client.room_send.return_value = response
        with patch.object(module, "RoomSendResponse", type(response)):
            await self.dispatch(event)
            await self.dispatch(event)
        self.bot.client.room_send.assert_awaited_once()
        self.assertEqual(self.bot.client.room_send.call_args.kwargs["content"]["body"], reply)

    async def test_glide_no_reply_never_sends(self):
        self.bot.adjudicate.return_value = None
        await self.dispatch(self.evt())
        self.bot.client.room_send.assert_not_awaited()

    async def test_distinct_followup_is_not_blocked_by_old_cooldown(self):
        from unittest.mock import MagicMock

        self.bot.state["last_reply_ms"][self.room] = 1_000_000
        self.bot.adjudicate.return_value = ("decline_offer", "Thanks for the offer!")
        response = MagicMock()
        response.event_id = "$bot-reply"
        self.bot.client.room_send.return_value = response
        with patch.object(module, "RoomSendResponse", type(response)):
            await self.dispatch(self.evt())
        self.bot.client.room_send.assert_awaited_once()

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


class UnansweredAlertTests(unittest.IsolatedAsyncioTestCase):
    room = "!new:example.org"
    buyer = "@facebook_123:example.org"

    def setUp(self):
        from unittest.mock import AsyncMock, Mock

        self.bot = object.__new__(module.Bot)
        self.bot.state = {
            "manual_rooms": [],
            "replies_sent": {},
            "handovers": {},
            "unanswered_alerts": {},
            "unanswered_alert_since": 900_000,
        }
        self.bot.cfg = {"unanswered_alert_seconds": 180}
        self.bot.self_senders = {"@self:example.org"}
        self.bot.user_id = "@self:example.org"
        self.bot.bridge_listing_names = {self.room: "Gaurav · Laptop"}
        self.bot.persist = Mock()
        self.chunk = [
            {"type": "m.room.encrypted", "sender": self.buyer, "event_id": "$prompt", "origin_server_ts": 1_000_000},
            {"type": "m.room.encrypted", "sender": self.buyer, "event_id": "$first", "origin_server_ts": 999_990},
        ]
        self.bot.api = types.SimpleNamespace(messages=AsyncMock(side_effect=lambda *a, **k: {"chunk": self.chunk}))

    async def check(self, now_s=1_200.0, busy=frozenset()):
        with patch.object(module.time, "time", return_value=now_s):
            return await self.bot.alert_if_unanswered(self.room, busy)

    async def test_new_chat_without_reply_pings_once_in_chat(self):
        with patch.object(module, "send_seller_ping", return_value="$alert") as ping:
            self.assertTrue(await self.check())
            self.assertFalse(await self.check())
        ping.assert_called_once()
        args = ping.call_args.args
        self.assertEqual((args[1], args[2], args[3]), (self.room, "@self:example.org", "$prompt"))
        self.assertTrue(args[4].startswith("chatterbox-unanswered-"))
        self.assertEqual(args[5], module.UNANSWERED_ALERT_TEXT)
        self.assertEqual(
            self.bot.state["unanswered_alerts"][self.room], {"event_id": "$prompt", "notification_event_id": "$alert"}
        )

    async def test_waits_for_the_delay_and_in_flight_decisions(self):
        with patch.object(module, "send_seller_ping") as ping:
            self.assertFalse(await self.check(now_s=1_100.0))
            self.assertFalse(await self.check(busy=frozenset({"$prompt"})))
        ping.assert_not_called()

    async def test_answered_or_old_chats_never_ping(self):
        cases = [
            lambda: self.chunk.insert(
                1, {"type": "m.room.encrypted", "sender": "@self:example.org", "origin_server_ts": 999_995}
            ),
            lambda: self.bot.state["manual_rooms"].append(self.room),
            lambda: self.bot.state["replies_sent"].update({self.room: ["availability"]}),
            lambda: self.bot.state["handovers"].update({self.room: {}}),
            lambda: self.bot.state.update(unanswered_alert_since=1_000_001),
            lambda: self.chunk.clear(),
        ]
        with patch.object(module, "send_seller_ping") as ping:
            for change in cases:
                self.setUp()
                change()
                self.assertFalse(await self.check())
        ping.assert_not_called()

    async def test_falls_back_to_handover_room(self):
        self.bot.cfg["handover_room_id"] = "!alerts:example.org"
        with (
            patch.object(module, "send_seller_ping", side_effect=OSError()),
            patch.object(module, "send_handover_notification", return_value="$fallback") as fallback,
        ):
            self.assertTrue(await self.check())
        self.assertEqual(fallback.call_args.args[0], "!alerts:example.org")
        self.assertIn("No reply sent", fallback.call_args.args[3])
        self.assertIn(self.room, fallback.call_args.args[3])

    async def test_failure_without_fallback_retries_later(self):
        with patch.object(module, "send_seller_ping", side_effect=[OSError(), "$alert"]) as ping:
            with self.assertRaises(OSError):
                await self.check()
            self.assertNotIn(self.room, self.bot.state["unanswered_alerts"])
            self.assertTrue(await self.check())
        self.assertEqual(ping.call_args_list[0].args[4], ping.call_args_list[1].args[4])

    def test_alert_delay_config(self):
        base = {"marketplace_space_id": "!a:b", "send_enabled": False, "self_senders": ["@x:b"]}
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "config.json"
            path.write_text(json.dumps(base))
            self.assertEqual(module.load_config(path)["unanswered_alert_seconds"], 180)
            for bad in (0, -1, "60", True, 90000):
                path.write_text(json.dumps(dict(base, unanswered_alert_seconds=bad)))
                with self.assertRaises(ValueError):
                    module.load_config(path)


class BuyerReadyPingTests(unittest.TestCase):
    def test_unmutes_then_pings_without_a_bridgeable_message(self):
        calls = []

        def request(root, token, path, method="GET", content=None):
            calls.append((token, method, path, content))
            if path.endswith("joined_members"):
                return {"joined": {"@self:example.org": {}}}
            if method == "DELETE":
                raise module.urllib.error.HTTPError(path, 404, "none", {}, io.BytesIO())
            return {"event_id": "$ping"}

        def bot(path, method="GET", content=None):
            if path == "account/whoami":
                return {"user_id": "@bot:example.org"}
            return request("", "bot", path, method, content)

        api = types.SimpleNamespace(homeserver="https://example.org", token="seller")
        with (
            patch.object(module, "matrix_request", request),
            patch.object(module, "notification_requester", return_value=bot),
        ):
            self.assertEqual(
                module.send_buyer_ready_ping(api, "!r:example.org", "@self:example.org", "$buyer", "txn", 75), "$ping"
            )
        sends = [c for c in calls if "/send/" in c[2]]
        self.assertEqual([c[0] for c in sends], ["bot"])
        self.assertEqual(sends[0][3]["msgtype"], "m.notice")
        self.assertEqual(sends[0][3]["m.relates_to"]["m.in_reply_to"]["event_id"], "$buyer")
        self.assertEqual([c[1] for c in calls], ["GET", "POST", "POST", "DELETE", "PUT", "PUT", "PUT"])


class LiveRepliesTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        from unittest.mock import AsyncMock, Mock

        self.handler = object.__new__(module.LiveReplies)
        self.handler.bot = types.SimpleNamespace(
            started_ms=1_000_000,
            self_senders={"@self:example.org"},
            _seen=set(),
            state={},
            cfg={},
            detect_manual_history=AsyncMock(),
            handle_event=AsyncMock(),
            listing_for_room=Mock(return_value=(75, True)),
        )
        self.handler.tasks = {}
        self.handler.locks = {}
        self.handler.audited = set()
        self.handler.verify = AsyncMock(return_value=True)
        self.handler.decrypt = AsyncMock()
        self.room = types.SimpleNamespace(room_id="!new:example.org", encrypted=True)

    def evt(self, event_id="$new", stamp=1_000_005):
        return types.SimpleNamespace(
            event_id=event_id, server_timestamp=stamp, sender="@facebook_123:example.org", body="Is this available?"
        )

    async def test_inactive_and_unknown_manual_requests_never_fetch_messages(self):
        from unittest.mock import AsyncMock

        self.handler.bot.api = types.SimpleNamespace(fetch=AsyncMock(), messages=AsyncMock())
        for available, status in [(False, "listing_inactive"), (None, "listing_unverified")]:
            self.handler.bot.listing_for_room.return_value = (5, available)
            for dry_run in (False, True):
                self.assertEqual(
                    (await self.handler.manual_reply(self.room.room_id, "$old", dry_run=dry_run))["status"], status
                )
        self.handler.bot.api.fetch.assert_not_awaited()
        self.handler.bot.api.messages.assert_not_awaited()
        self.handler.decrypt.assert_not_awaited()
        self.handler.bot.handle_event.assert_not_awaited()

    async def test_inactive_live_event_never_decrypts_or_audits(self):
        self.handler.bot.listing_for_room.return_value = (5, False)
        event = self.evt()
        with patch.object(module.time, "time", return_value=1_000.010):
            await self.handler.process(self.room.room_id, event)
        self.handler.decrypt.assert_not_awaited()
        self.handler.bot.detect_manual_history.assert_not_awaited()
        self.handler.bot.handle_event.assert_not_awaited()

    async def test_inactive_join_never_fetches_history(self):
        from unittest.mock import AsyncMock

        self.handler.bot.client = types.SimpleNamespace(room_messages=AsyncMock())
        self.handler.bot.listing_for_room.return_value = (5, False)
        await self.handler.recover_new_join(self.room)
        self.handler.bot.client.room_messages.assert_not_awaited()

    async def test_manual_reply_exact_old_event_uses_shared_handler(self):
        from unittest.mock import AsyncMock, Mock

        event = self.evt("$old", 100)
        self.handler.bot.state = {"attempts": {}}
        self.handler.bot.api = types.SimpleNamespace(
            room_path=Mock(return_value="event/path"),
            fetch=AsyncMock(return_value={"type": "m.room.encrypted", "event_id": "$old", "sender": event.sender}),
        )
        self.handler.decrypt.return_value = event
        self.handler.bot.handle_event.return_value = "$reply"
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module.MegolmEvent, "from_dict", return_value=object()),
        ):
            result = await self.handler.manual_reply(self.room.room_id, "$old")
        self.assertEqual(result["status"], "sent")
        self.assertEqual(result["reply_event_id"], "$reply")
        self.handler.bot.handle_event.assert_awaited_once_with(self.room.room_id, event, replay=True)

    async def test_manual_reply_explicit_choice_is_forwarded(self):
        from unittest.mock import AsyncMock, Mock

        event = self.evt("$old", 100)
        self.handler.bot.state = {"attempts": {}}
        self.handler.bot.api = types.SimpleNamespace(
            room_path=Mock(return_value="event/path"),
            fetch=AsyncMock(return_value={"type": "m.room.encrypted", "event_id": "$old", "sender": event.sender}),
        )
        self.handler.decrypt.return_value = event
        self.handler.bot.handle_event.return_value = "$reply"
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module.MegolmEvent, "from_dict", return_value=object()),
        ):
            result = await self.handler.manual_reply(self.room.room_id, "$old", "decline_offer")
        self.assertEqual(result["status"], "sent")
        self.handler.bot.handle_event.assert_awaited_once_with(
            self.room.room_id, event, replay=True, manual_choice="decline_offer"
        )

    async def test_manual_dry_run_does_not_audit_or_send(self):
        from unittest.mock import AsyncMock, Mock

        event = self.evt("$old", 100)
        self.handler.bot.state = {"attempts": {}}
        self.handler.bot.api = types.SimpleNamespace(
            room_path=Mock(return_value="event/path"),
            fetch=AsyncMock(return_value={"type": "m.room.encrypted", "event_id": "$old", "sender": event.sender}),
        )
        self.handler.decrypt.return_value = event
        self.handler.bot.handle_event.return_value = {"status": "would_reply", "body": "preview"}
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module.MegolmEvent, "from_dict", return_value=object()),
        ):
            result = await self.handler.manual_reply(self.room.room_id, "$old", dry_run=True)
        self.assertEqual(result["body"], "preview")
        self.handler.bot.detect_manual_history.assert_not_awaited()
        self.handler.bot.handle_event.assert_awaited_once_with(
            self.room.room_id, event, replay=True, manual_choice=None, dry_run=True
        )
        self.assertEqual(self.handler.bot.state["attempts"], {})

    async def test_manual_reply_never_repeats_uncertain_attempt(self):
        import hashlib

        key = hashlib.sha256((self.room.room_id + "\0$old").encode()).hexdigest()[:32]
        self.handler.bot.state = {"attempts": {key: "started"}}
        result = await self.handler.manual_reply(self.room.room_id, "$old")
        self.assertEqual(result["status"], "uncertain")
        self.handler.bot.handle_event.assert_not_awaited()
        self.handler.bot.state["attempts"][key] = "sent"
        self.assertEqual((await self.handler.manual_reply(self.room.room_id, "$old"))["status"], "already_sent")

    async def test_manual_reply_rejects_non_marketplace(self):
        self.handler.verify.return_value = False
        result = await self.handler.manual_reply(self.room.room_id, "$old")
        self.assertEqual(result["status"], "not_marketplace")
        self.handler.bot.handle_event.assert_not_awaited()

    async def test_pending_recovery_admits_recent_pre_restart_event(self):
        event = self.evt("$missed", 999_999)
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module.time, "time", return_value=1_000.010),
        ):
            self.handler.offer(self.room, event, recovery=True)
            self.handler.offer(self.room, event, recovery=True)
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.handler.bot.handle_event.assert_awaited_once_with(self.room.room_id, event, recovery=True)

    async def test_pending_recovery_skips_seller_and_inactive_rooms(self):
        from unittest.mock import AsyncMock

        room = self.room.room_id
        self.handler.bot.allowed_rooms = {room}
        self.handler.bot.refresh_rooms = AsyncMock()
        self.handler.bot.client = types.SimpleNamespace(rooms={room: self.room})
        self.handler.bot.api = types.SimpleNamespace(
            messages=AsyncMock(
                return_value={
                    "chunk": [{"type": "m.room.encrypted", "sender": "@self:example.org", "origin_server_ts": 1000005}]
                }
            )
        )
        self.handler.bot.alert_if_unanswered = AsyncMock()
        with patch.object(module.time, "time", return_value=1_000.010):
            await self.handler.recover_pending()
            self.handler.decrypt.assert_not_awaited()
            self.handler.bot.listing_for_room.return_value = (75, False)
            await self.handler.recover_pending()
        self.handler.bot.api.messages.assert_awaited_once()
        self.assertEqual(self.handler.bot.alert_if_unanswered.await_count, 2)
        await self.handler.locks[room].acquire()
        await self.handler.recover_pending()
        self.assertEqual(self.handler.bot.alert_if_unanswered.await_count, 2)

    async def test_live_only_and_dedup(self):
        event = self.evt()
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module.time, "time", return_value=1_000.010),
        ):
            self.handler.offer(self.room, self.evt("$old", 999_999))
            self.handler.offer(self.room, event)
            self.handler.offer(self.room, event)
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.handler.bot.handle_event.assert_awaited_once_with(self.room.room_id, event)
        self.handler.bot.detect_manual_history.assert_awaited_once_with({self.room.room_id})

    async def test_delayed_encrypted_event_recovered(self):
        from unittest.mock import AsyncMock

        class Encrypted:
            event_id = "$enc"
            server_timestamp = 1_000_005
            sender = "@facebook_123:example.org"

        event = self.evt("$enc")
        self.handler.decrypt.side_effect = [None, event]
        self.handler.request_missing_key = AsyncMock()
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module, "MegolmEvent", Encrypted),
            patch.object(module.time, "time", return_value=1_000.010),
            patch.object(module.asyncio, "sleep", AsyncMock()),
        ):
            self.handler.offer(self.room, Encrypted())
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.assertEqual(self.handler.decrypt.await_count, 2)
        self.handler.request_missing_key.assert_awaited_once()
        self.handler.bot.handle_event.assert_awaited_once_with(self.room.room_id, event)

    async def test_sync_new_join_schedules_recovery(self):
        from unittest.mock import AsyncMock

        class Member:
            state_key = "@self:example.org"
            membership = "join"
            server_timestamp = 1_000_005

        self.handler.bot.user_id = Member.state_key
        self.handler.bot.client = types.SimpleNamespace(rooms={self.room.room_id: self.room})
        self.handler.join_recovery_tasks = set()
        self.handler.recover_new_join = AsyncMock()
        info = types.SimpleNamespace(state=[Member()], timeline=types.SimpleNamespace(events=[]))
        response = types.SimpleNamespace(rooms=types.SimpleNamespace(join={self.room.room_id: info}))
        with patch.object(module, "RoomMemberEvent", Member), patch.object(module.time, "time", return_value=1_000.010):
            await self.handler.on_sync(response)
            await module.asyncio.gather(*list(self.handler.join_recovery_tasks))
        self.handler.recover_new_join.assert_awaited_once_with(self.room)

    async def test_new_join_recovers_only_fresh_events(self):
        from unittest.mock import AsyncMock

        fresh, stale = self.evt("$fresh"), self.evt("$stale", 999_999)

        class Response:
            chunk: ClassVar[list[Any]] = [fresh, stale]

        self.handler.bot.client = types.SimpleNamespace(room_messages=AsyncMock(return_value=Response()))
        with (
            patch.object(module, "RoomMessagesResponse", Response),
            patch.object(module, "RoomMessageText", type(fresh)),
            patch.object(module.time, "time", return_value=1_000.010),
        ):
            await self.handler.recover_new_join(self.room)
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.handler.bot.handle_event.assert_awaited_once_with(self.room.room_id, fresh)

    async def test_non_marketplace_never_replies(self):
        self.handler.verify.return_value = False
        event = self.evt(stamp=1_000_005)
        with (
            patch.object(module, "RoomMessageText", type(event)),
            patch.object(module.time, "time", return_value=1_020.0),
        ):
            self.handler.offer(self.room, event)
            await module.asyncio.gather(*list(self.handler.tasks.values()))
        self.handler.bot.handle_event.assert_not_awaited()


class BridgePromptTests(unittest.IsolatedAsyncioTestCase):
    async def test_exact_bridge_prompt(self):
        from unittest.mock import AsyncMock

        bot = object.__new__(module.Bot)
        bot.self_senders = {"@self:x"}
        latest = {
            "type": "m.room.encrypted",
            "event_id": "$prompt",
            "sender": "@facebook_buyer:x",
            "origin_server_ts": 10005,
        }
        previous = {
            "type": "m.room.encrypted",
            "event_id": "$offer",
            "sender": "@facebook_buyer:x",
            "origin_server_ts": 10000,
        }
        bot.api = types.SimpleNamespace(messages=AsyncMock(return_value={"chunk": [latest, previous]}))

        class Text:
            def __init__(self, event_id, body):
                self.event_id, self.body = event_id, body

        class Response:
            chunk: ClassVar[list[Any]] = [Text("$prompt", "Send a quick response"), Text("$offer", "20$ ?")]

        bot.client = types.SimpleNamespace(room_messages=AsyncMock(return_value=Response()))
        with patch.object(module, "RoomMessagesResponse", Response), patch.object(module, "RoomMessageText", Text):
            self.assertTrue(await bot.is_latest_inbound("!room:x", "$offer"))
            Response.chunk[1].body = "hello! is this listing still up?"
            self.assertTrue(await bot.is_latest_inbound("!room:x", "$offer"))
            Response.chunk[0].body = "Message sent"
            self.assertTrue(await bot.is_latest_inbound("!room:x", "$offer"))
            extra = dict(latest, event_id="$quick", origin_server_ts=10004)
            bot.api.messages.return_value = {"chunk": [latest, extra, previous]}
            Response.chunk.insert(1, Text("$quick", "Send a quick response"))
            self.assertTrue(await bot.is_latest_inbound("!room:x", "$offer"))
            Response.chunk[0].body = "Your rating was submitted"
            self.assertFalse(await bot.is_latest_inbound("!room:x", "$offer"))
            Response.chunk.pop(1)
            bot.api.messages.return_value = {"chunk": [latest, previous]}
            Response.chunk[0].body = "Actually, no thanks"
            self.assertFalse(await bot.is_latest_inbound("!room:x", "$offer"))
            Response.chunk[0].body = "Send a quick response"
            latest["sender"] = "@self:x"
            self.assertFalse(await bot.is_latest_inbound("!room:x", "$offer"))


class StandaloneTests(unittest.IsolatedAsyncioTestCase):
    async def test_foreign_or_unpinned_device_is_never_trusted(self):
        client = unittest.mock.Mock()
        other = unittest.mock.Mock(user_id="@other:test", id="X")
        mine = unittest.mock.Mock(user_id="@me:test", id="Y")
        self.assertFalse(await module.trust_own_device(client, None, "@me:test", "pin", other))
        self.assertFalse(await module.trust_own_device(client, None, "@me:test", "", mine))
        client.verify_device.assert_not_called()

    async def test_unsigned_own_device_is_refused(self):
        client = unittest.mock.Mock()
        mine = unittest.mock.Mock(user_id="@me:test", id="Y", deleted=False)
        api = unittest.mock.Mock(root="http://test/", headers={})
        response = unittest.mock.MagicMock()
        response.__enter__.return_value.read.return_value = b"{}"
        with unittest.mock.patch.object(module.urllib.request, "urlopen", return_value=response):
            self.assertFalse(await module.trust_own_device(client, api, "@me:test", "pin", mine))
        client.verify_device.assert_not_called()

    async def test_initial_sync_never_processes_history(self):
        order = []
        client = unittest.mock.Mock(should_upload_keys=False, should_query_keys=False)
        client.sync = unittest.mock.AsyncMock(
            side_effect=lambda **kw: order.append("initial-sync") or object.__new__(module.SyncResponse)
        )
        client.add_event_callback.side_effect = lambda *a: order.append("callbacks")
        client.sync_forever = unittest.mock.AsyncMock(side_effect=lambda **kw: order.append("live"))
        client.close = unittest.mock.AsyncMock()
        live = unittest.mock.Mock(close=unittest.mock.AsyncMock())
        env = {
            "MATRIX_USER_ID": "@me:test",
            "MATRIX_HOMESERVER_URL": "http://test",
            "MATRIX_DEVICE_ID": "D",
            "MATRIX_STORE_PATH": "/nonexistent",
            "MATRIX_ACCESS_TOKEN": "t",
        }
        with (
            unittest.mock.patch.object(module, "read_env", return_value=env),
            unittest.mock.patch.object(module, "AsyncClient", return_value=client),
            unittest.mock.patch.object(module, "LiveReplies", return_value=live),
        ):
            await module.serve(Path("unused"))
        self.assertEqual(order, ["initial-sync", "callbacks", "live"])
        live.offer.assert_not_called()
        live.close.assert_awaited_once()

    def test_bad_recovery_key_is_rejected(self):
        with self.assertRaises(ValueError):
            module.decode_recovery_key("EsTc 1111")


if __name__ == "__main__":
    unittest.main()
