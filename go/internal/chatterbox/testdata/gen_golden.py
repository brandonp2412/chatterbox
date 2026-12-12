import importlib.util, json, sys, types, tempfile
from pathlib import Path
nio = types.ModuleType("nio"); 
for n in "AsyncClient AsyncClientConfig MegolmEvent RoomKeyRequestResponse RoomMemberEvent RoomMessagesResponse RoomMessageText RoomSendResponse SyncError SyncResponse".split():
    setattr(nio, n, type(n, (), {}))
exc = types.ModuleType("nio.exceptions"); exc.OlmUnverifiedDeviceError = type("E", (Exception,), {})
ms = types.ModuleType("matrix_support")
for n in "decode_recovery_key decrypt_backup_record own_device_is_cross_signed".split(): setattr(ms, n, lambda *a, **k: None)
sys.modules.update({"nio": nio, "nio.exceptions": exc, "matrix_support": ms})
spec = importlib.util.spec_from_file_location("mr", sys.argv[1]); m = importlib.util.module_from_spec(spec); spec.loader.exec_module(m)

out = {"glide": [], "candidates": [], "address": [], "handover": [], "config": [], "ping": []}
cfgs = [
  None, {}, {"pickup_location": "Hauraki, near Takapuna"},
  {"pickup_location": "Testville", "replies": {"hold": "Not holding, sorry. {listed}", "condition": "Works {{fine}} at {price}.", "greeting": "Kia ora! {pickup}"}},
  {"replies": {"condition": "It works fine, no problems.", "payment": "Cash or bank transfer.", "pickup_payment": "Cash on pickup please."}, "pickup_location": "x"},
]
for ci, cfg in enumerate(cfgs):
    for price in (None, 0, 75, 1000000):
        for avail in (True, False, None):
            cand = m.reply_candidates(price, avail, cfg)
            out["candidates"].append({"cfg": ci, "price": price, "available": avail, "keys": list(cand), "values": list(cand.values())})
history = [{"role": "buyer", "text": "Hi \"there\" \\ é 😀\n\ttab\x01\x1f\x7f"}, {"role": "seller", "text": "Yes, it's available! Are you interested?"}]
for ci, cfg in enumerate(cfgs):
    for price in (None, 75):
        for policy in (None, [], ["The seller's price is firm.", "Cash only.", "Ünïcode ✓"]):
            cand = m.reply_candidates(price, True, cfg)
            req = m.glide_request("Buyer · SSD 1TB", history, "Is this still available? Ünï 😀", cand, True,
                                  price=price, pickup_location=(cfg or {}).get("pickup_location", ""), policy=policy)
            wire = json.dumps({"state": req["state"], "questions": req["questions"]}, ensure_ascii=False, allow_nan=False)
            out["glide"].append({"cfg": ci, "price": price, "policy": policy, "wire": wire})
for cfg, price in [({}, 75), ({"pickup_address": " 2/26 Example Road, Testville "}, 75), ({"pickup_address": "1 Test St", "pickup_address_message": "See you at {address}, {listed} cash. {pickup} {price}", "pickup_location": "P"}, None)]:
    out["address"].append({"cfg": cfg, "price": price, "text": m.pickup_address_message(cfg, price)})
long = "Ünï😀" * 200 + "end"
for price in (None, 75):
    out["handover"].append({"price": price, "text": m.handover_message("!r:x", "$e", "Buyer · SSD", price, long, "$")})
for price in (None, 75):
    for addr in (None, True, False):
        captured = {}
        m.send_seller_ping = lambda api, room, owner, ev, txn, body: captured.setdefault("b", body)
        m.send_buyer_ready_ping(None, "!r", "@o", "$e", "t", price, "$", addr)
        out["ping"].append({"price": price, "address": addr, "text": captured["b"]})
base = {"marketplace_space_id": "!a:b", "send_enabled": False, "self_senders": ["@x:b"]}
cases = [{}, {"glide_timeout_seconds": 3600}, {"glide_timeout_seconds": 3601}, {"glide_timeout_seconds": True},
  {"glide_min_confidence": 1}, {"glide_min_confidence": 1.5}, {"handover_room_id": "nope"}, {"handover_room_id": ""},
  {"replies": {"bogus": "x"}}, {"replies": {"hold": "{nope}"}}, {"replies": {"no_reply": "x"}}, {"replies": {"hold": 5}},
  {"pickup_location": 5}, {"pickup_address": 5}, {"pickup_address_message": "No placeholder"}, {"pickup_address_message": "{address} {nope}"},
  {"policy": "x"}, {"policy": ["a", 1]}, {"unanswered_alert_seconds": 0}, {"unanswered_alert_seconds": 86400},
  {"send_enabled": "yes"}, {"self_senders": []}, {"marketplace_space_id": "#a:b"}, {"currency_symbol": 1}]
with tempfile.TemporaryDirectory() as d:
    p = Path(d) / "c.json"
    for extra in cases:
        p.write_text(json.dumps(dict(base, **extra)))
        try:
            c = m.load_config(p); ok = True
            summary = {k: c[k] for k in ("glide_min_confidence", "glide_timeout_seconds", "handover_min_confidence", "unanswered_alert_seconds")}
        except Exception as e:
            ok = False; summary = None
        out["config"].append({"extra": extra, "ok": ok, "summary": summary})
print(json.dumps(out, ensure_ascii=False, indent=1))
