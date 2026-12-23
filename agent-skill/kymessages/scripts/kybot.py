#!/usr/bin/env python3
"""A KyMessages bot as an end-to-end encrypted device (E4 of the e2ee design).

The bot's keys live only in its state file, never on the server. Its owner vouches for the
device in KyMessages ("Your bots") after comparing the code `init` prints. The bot trusts what
a person's browser trusts, checked the same way: a member's master key is pinned on first sight
(self-bound, ML-DSA-65 + Ed25519), and only devices that key cross-signed and lists on its newest
signed device list get room keys or are believed; a bot's devices only through its owner's signed
list. Lists only move forward, so the server cannot add a device or bring a removed one back.

    KYMESSAGES_SERVER_URL=https://chat.example.com KYMESSAGES_ACCESS_TOKEN=kybot_... kybot.py init
    kybot.py sync                      # read room keys sent to this device
    kybot.py read ROOM_ID [--limit N]  # decrypted messages, one JSON object per line
    kybot.py send ROOM_ID TEXT [--file PATH]
    kybot.py download ROOM_ID MESSAGE_ID ATTACHMENT_ID OUT
    kybot.py decrypt < message.json    # one message (a WebSocket frame's message)

Requires vodozemac==0.10.0 and cryptography>=50 (requirements.txt).
"""
from __future__ import annotations

import argparse
import base64
import fcntl
import hashlib
import json
import os
import re
import secrets
import struct
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

import vodozemac as vz
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hpke
from cryptography.hazmat.primitives.asymmetric import ed25519, mldsa, mlkem, x25519
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

# --- Formats (internal/e2eeid, web/src/crypto): never change one here alone ---

ALG = "mldsa65+ed25519"
TAG = ALG.encode() + b"\0"
MLDSA65_PUB, MLDSA65_SIG = 1952, 3309
DOMAIN_MASTER = "kymessages.master.v1"
DOMAIN_DEVICE = "kymessages.device.v2"
DOMAIN_DEVICE_V3 = "kymessages.device.v3"  # a device with its X-Wing key (E7)
XWING_PUB = 1216
DOMAIN_DEVICE_LIST = "kymessages.device-list.v1"
DOMAIN_BOT_DEVICES = "kymessages.bot-devices.v1"
DOMAIN_BOT_DEVICES_V2 = "kymessages.bot-devices.v2"  # over each device's X-Wing key too (E7)
ROOM_KEY_TYPE = "kymessages.room_key.v1"
ROOM_KEY_TYPE_V2 = "kymessages.room_key.v2"  # the session key sealed to the recipient's X-Wing key
INFO_ROOM_KEY = b"kymessages.room-key.v1"
ROTATE_AFTER_MESSAGES = 100
ROTATE_AFTER_S = 7 * 24 * 3600
OTK_TARGET = 50
CHUNK = 64 << 10
ATT_LABEL = b"kymessages.attachment.v1"
MAX_CIPHERTEXT = 100 << 20
MAX_REVISION = 2**53 - 1  # the largest whole number every client reads exactly
OLDER = "an older version of this message"
MAX_MESSAGE_BYTES, MAX_INNER_BYTES = 16 << 10, 32 << 10  # web/src/chat/e2ee.ts


def b64(b: bytes) -> str:
    return base64.b64encode(b).decode().rstrip("=")


def unb64(s: str, length: int | None = None) -> bytes:
    """Canonical unpadded base64 only: one value has one spelling."""
    if not isinstance(s, str) or not s or any(c not in "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/" for c in s):
        raise ValueError("not base64")
    b = base64.b64decode(s + "=" * (-len(s) % 4))
    if b64(b) != s or (length is not None and len(b) != length):
        raise ValueError("not canonical base64")
    return b


def fields(*fs: bytes) -> bytes:
    return b"".join(struct.pack(">I", len(f)) + f for f in fs)


def phash(*args: str) -> str:
    return hashlib.sha256(fields(*(a.encode() for a in args))).hexdigest()


def hybrid_verify(pub_b64: str, label: str, msg: bytes, sig_b64: str) -> bool:
    """ky-primitives hybridsig: both ML-DSA-65 and Ed25519 must verify over SHA-256(label 0 msg)."""
    try:
        pub, sig = unb64(pub_b64), unb64(sig_b64)
    except ValueError:
        return False
    if not pub.startswith(TAG) or len(pub) != len(TAG) + MLDSA65_PUB + 32:
        return False
    if not sig.startswith(TAG) or len(sig) != len(TAG) + MLDSA65_SIG + 64:
        return False
    pub, sig = pub[len(TAG):], sig[len(TAG):]
    digest = hashlib.sha256(label.encode() + b"\0" + msg).digest()
    try:
        mldsa.MLDSA65PublicKey.from_public_bytes(pub[:MLDSA65_PUB]).verify(sig[:MLDSA65_SIG], digest)
        ed25519.Ed25519PublicKey.from_public_bytes(pub[MLDSA65_PUB:]).verify(sig[MLDSA65_SIG:], digest)
    except (InvalidSignature, ValueError):
        return False
    return True


def fingerprint(pub_b64: str) -> str:
    return hashlib.sha256(b"kymessages.master-fingerprint.v1\0" + unb64(pub_b64)).hexdigest()


def master_self_msg(tenant: str, user: str, pub_b64: str) -> bytes:
    return fields(ALG.encode(), tenant.encode(), user.encode(), unb64(pub_b64))


def device_msg(tenant: str, user: str, device: str, curve: str, ed: str) -> bytes:
    return fields(*(v.encode() for v in (ALG, tenant, user, device, curve, ed)))


def cross_signed(master_b64: str, tenant: str, user: str, d: dict) -> bool:
    """d carries its master key's cross-signature: over its X-Wing key too (kymessages.device.v3)
    when one is listed, so a listed key is always the one the master key vouched for."""
    sig = d.get("master_signature", "")
    x = d.get("xwing_key")
    if x is None:
        return hybrid_verify(master_b64, DOMAIN_DEVICE, device_msg(tenant, user, d["device_id"], d["curve25519"], d["ed25519"]), sig)
    try:
        raw = unb64(x, XWING_PUB) if isinstance(x, str) else None
    except ValueError:
        raw = None
    msg = fields(*(v.encode() for v in (ALG, tenant, user, d["device_id"], d["curve25519"], d["ed25519"])), raw) if raw else None
    return msg is not None and hybrid_verify(master_b64, DOMAIN_DEVICE_V3, msg, sig)


def device_list_msg(tenant: str, user: str, version: int, epoch: int, ids: list[str]) -> bytes:
    if ids != sorted(set(ids)):
        raise ValueError("device list must be sorted and distinct")
    return fields(*(v.encode() for v in (ALG, tenant, user, str(version), str(epoch), *ids)))


def bot_devices_domain(devices: list[dict]) -> str:
    return DOMAIN_BOT_DEVICES_V2 if any("xwing_key" in d for d in devices) else DOMAIN_BOT_DEVICES


def bot_devices_msg(tenant: str, owner: str, version: int, bot: str, epoch: int, devices: list[dict]) -> bytes:
    """Under DOMAIN_BOT_DEVICES_V2 each device also carries its raw X-Wing key (empty if none)."""
    ids = [d["device_id"] for d in devices]
    if ids != sorted(set(ids)):
        raise ValueError("bot devices must be sorted and distinct")
    v2 = bot_devices_domain(devices) == DOMAIN_BOT_DEVICES_V2
    fs = [v.encode() for v in (ALG, tenant, owner, str(version), bot, str(epoch))]
    for d in devices:
        fs += [d["device_id"].encode(), d["curve25519"].encode(), d["ed25519"].encode()]
        if v2:
            fs.append(unb64(d["xwing_key"], XWING_PUB) if "xwing_key" in d else b"")
    return fields(*fs)


def device_code(bot: str, device: str, curve: str, ed: str, xwing: str | None = None) -> str:
    """What the owner compares before vouching (web/src/crypto/engine.ts botDeviceCode); v2
    covers the X-Wing key too."""
    h = (phash("kymessages.bot-device-code.v2", bot, device, curve, ed, xwing) if xwing
         else phash("kymessages.bot-device-code.v1", bot, device, curve, ed))[:20]
    return "-".join(h[i:i + 4] for i in range(0, 20, 4))


# X-Wing HPKE (KEM 0x647A, HKDF-SHA256, AES-256-GCM) by pyca cryptography, as ky-primitives
# xwing.Seal: a version byte, then the HPKE encapsulation and ciphertext. Spec §3.2 (E7).
XWING_SUITE = hpke.Suite(hpke.KEM.MLKEM768_X25519, hpke.KDF.HKDF_SHA256, hpke.AEAD.AES_256_GCM)
XWING_VERSION = b"\x01"


def shared_tag(t: dict) -> str:
    """What a room key went to: the curve25519 key, marked when sealed (engine.ts sharedTag), so a
    device that gains an X-Wing key gets a new session."""
    return t["curve25519"] + "+pq" if t.get("xwing") else t["curve25519"]


def xwing_parts(seed: bytes) -> tuple[mlkem.MLKEM768PrivateKey, x25519.X25519PrivateKey]:
    """The X-Wing seed expands as the X-Wing draft does: SHAKE256 to 96 bytes, the ML-KEM-768
    seed then the X25519 key."""
    if len(seed) != 32:
        raise ValueError("an X-Wing seed is 32 bytes")
    e = hashlib.shake_256(seed).digest(96)
    return mlkem.MLKEM768PrivateKey.from_seed_bytes(e[:64]), x25519.X25519PrivateKey.from_private_bytes(e[64:])


def xwing_public(seed: bytes) -> str:
    m, x = xwing_parts(seed)
    return b64(m.public_key().public_bytes_raw() + x.public_key().public_bytes_raw())


def room_key_info(sender_user: str, sender_device: str, sender_key: str, recipient_user: str, recipient_device: str, room: str, session: str) -> bytes:
    return INFO_ROOM_KEY + b"\0" + fields(*(v.encode() for v in (sender_user, sender_device, sender_key, recipient_user, recipient_device, room, session)))


def xwing_seal(pub_b64: str, info: bytes, msg: bytes) -> str:
    raw = unb64(pub_b64, XWING_PUB)
    pub = hpke.MLKEM768X25519PublicKey(mlkem.MLKEM768PublicKey.from_public_bytes(raw[:-32]), x25519.X25519PublicKey.from_public_bytes(raw[-32:]))
    return b64(XWING_VERSION + XWING_SUITE.encrypt(msg, pub, info=info))


def xwing_open(seed: bytes, info: bytes, sealed_b64: str) -> bytes:
    sealed = unb64(sealed_b64)
    if sealed[:1] != XWING_VERSION:
        raise ValueError("unknown X-Wing seal version")
    return XWING_SUITE.decrypt(sealed[1:], hpke.MLKEM768X25519PrivateKey(*xwing_parts(seed)), info=info)


def device_signed(user: str, device: str, curve: str, ed: str) -> bytes:
    return f"kymessages.device.v1\n{user}\n{device}\n{curve}\n{ed}".encode()


def otk_signed(user: str, device: str, key_id: str, key: str) -> bytes:
    return f"kymessages.otk.v1\n{user}\n{device}\n{key_id}\n{key}".encode()


def ed_verify(ed_b64: str, msg: bytes, sig_b64: str) -> bool:
    try:
        ed25519.Ed25519PublicKey.from_public_bytes(unb64(ed_b64, 32)).verify(unb64(sig_b64, 64), msg)
    except (InvalidSignature, ValueError):
        return False
    return True


def valid_key(v: object) -> bool:
    try:
        unb64(v, 32)  # type: ignore[arg-type]
    except (ValueError, TypeError):
        return False
    return True


# --- Attachments: A256GCM-STREAM v1 (web/src/crypto/attachments.ts) ---

def _chunk_params(prefix: bytes, kind: str, index: int, final: bool) -> tuple[bytes, bytes]:
    flag = b"\1" if final else b"\0"
    return prefix + struct.pack(">I", index) + flag, ATT_LABEL + b"\0" + kind.encode() + struct.pack(">I", index) + flag


def encrypt_blob(data: bytes, kind: str = "file", chunk: int = CHUNK, key: bytes | None = None, prefix: bytes | None = None) -> tuple[bytes, dict]:
    key = key or secrets.token_bytes(32)
    prefix = prefix or secrets.token_bytes(7)
    aes = AESGCM(key)
    pieces = [data[i:i + chunk] for i in range(0, len(data), chunk)] or [b""]
    out = b"".join(aes.encrypt(*_order(prefix, kind, i, i == len(pieces) - 1, p)) for i, p in enumerate(pieces))
    return out, {"v": 1, "alg": "A256GCM-STREAM", "key": b64(key), "nonce_prefix": b64(prefix), "chunk_size": chunk,
                 "sha256": hashlib.sha256(out).hexdigest(), "ciphertext_size": len(out), "size": len(data)}


def _order(prefix: bytes, kind: str, i: int, final: bool, plain: bytes) -> tuple[bytes, bytes, bytes]:
    nonce, aad = _chunk_params(prefix, kind, i, final)
    return nonce, plain, aad


def decrypt_blob(ct: bytes, d: dict, kind: str = "file") -> bytes:
    """Checks length and SHA-256 of the whole ciphertext before opening any chunk."""
    chunk = d["chunk_size"]
    if d.get("v") != 1 or d.get("alg") != "A256GCM-STREAM" or not 4 << 10 <= chunk <= 4 << 20:
        raise ValueError("unknown attachment format")
    if len(ct) != d["ciphertext_size"] or hashlib.sha256(ct).hexdigest() != d["sha256"]:
        raise ValueError("attachment ciphertext does not match its descriptor")
    aes, prefix, full = AESGCM(unb64(d["key"], 32)), unb64(d["nonce_prefix"], 7), chunk + 16
    n = max(1, -(-len(ct) // full))
    last = len(ct) - (n - 1) * full
    if last < 16 or (n > 1 and last == 16) or len(ct) - 16 * n != d["size"]:
        raise ValueError("attachment ciphertext has the wrong length")
    out = []
    for i in range(n):
        nonce, aad = _chunk_params(prefix, kind, i, i == n - 1)
        out.append(aes.decrypt(nonce, ct[i * full:(i + 1) * full], aad))
    return b"".join(out)


# --- Versions of an edited message (docs/superpowers/specs/2026-11-22-e2ee-design.md §4) ---

def revision_of(inner: dict) -> int:
    """An edit's version number; 0 for the original and for an edit without one."""
    if "revision" not in inner:
        return 0
    n = inner["revision"]
    if inner.get("type") != "edit" or type(n) is not int or not 1 <= n <= MAX_REVISION:
        raise ValueError("malformed revision")
    return n


def original_ok(o) -> bool:
    """What an edit says about its message's first envelope is well formed: the browser's
    parseProvenance, fixed by tests/edit_versions.json."""
    if not isinstance(o, dict):
        return False
    if o.get("kind") == "legacy":
        rows = o.get("rows", [])
        return isinstance(rows, list) and len(rows) <= 10 and all(isinstance(r, str) and re.fullmatch(r"[A-Za-z0-9_-]{1,128}", r) for r in rows) and len(set(rows)) == len(rows)
    return o.get("kind") == "e5" and isinstance(o.get("ref"), str) and re.fullmatch(r"[A-Za-z0-9_-]{8,128}", o["ref"]) is not None \
        and type(o.get("files")) is int and 0 <= o["files"] <= 10


def version_after(kept: list | None, n: int, h: str, proven: bool = True) -> tuple[bool, list | None]:
    """Whether version (n, h) of a message may be shown after kept, and what is kept then: the
    browser's versionAfter, fixed by tests/edit_versions.json."""
    if kept and (n, h) < tuple(kept):
        return False, kept
    return True, kept if n == 0 or not proven else [n, h]


# --- Local state: the bot's keys, pins and sessions. Keep it private (0600). ---

class State:
    def __init__(self, path: str):
        self.path = path
        try:
            with open(path, encoding="utf-8") as f:
                self.d = json.load(f)
        except FileNotFoundError:
            self.d = {}

    def save(self) -> None:
        tmp = f"{self.path}.{os.getpid()}.tmp"
        fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(self.d, f)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, self.path)

    def __getitem__(self, k):
        return self.d.setdefault(k, {})

    @property
    def key(self) -> bytes:
        return unb64(self.d["pickle_key"], 32)


class Server:
    def __init__(self, url: str, token: str):
        u = urllib.parse.urlparse(url)
        if u.scheme != "https" and u.hostname not in ("127.0.0.1", "localhost", "::1"):
            raise SystemExit("KYMESSAGES_SERVER_URL must be https (or loopback)")
        self.url, self.token = url.rstrip("/"), token

    def call(self, method: str, path: str, body=None, raw: bytes | None = None, ctype: str = "application/json"):
        data = raw if raw is not None else (None if body is None else json.dumps(body).encode())
        req = urllib.request.Request(self.url + path, data=data, method=method,
                                     headers={"Authorization": "Bearer " + self.token, "Content-Type": ctype})
        try:
            with urllib.request.urlopen(req, timeout=60) as r:
                out = r.read()
        except urllib.error.HTTPError as e:
            raise SystemExit(f"{method} {path}: HTTP {e.code} {e.read()[:300].decode(errors='replace')}")
        return out if raw is not None and method == "GET" else (json.loads(out) if out else None)

    def get_bytes(self, path: str, limit: int) -> bytes:
        req = urllib.request.Request(self.url + path, headers={"Authorization": "Bearer " + self.token})
        with urllib.request.urlopen(req, timeout=120) as r:
            out = r.read(limit + 1)
        if len(out) > limit:
            raise ValueError("download larger than its descriptor")
        return out


class Bot:
    def __init__(self, server: Server, state: State, user_id: str | None = None):
        self.s, self.st = server, state
        self.user_id = user_id or state.d.get("user_id") or server.call("GET", "/api/auth/me")["user"]["id"]

    # Device setup

    def account(self) -> vz.Account:
        return vz.Account.from_pickle(self.st.d["account"], self.st.key)

    def keep(self, acct: vz.Account) -> None:
        self.st.d["account"] = acct.pickle(self.st.key)

    @property
    def device_id(self) -> str:
        return self.st.d["device_id"]

    def init(self) -> dict:
        if "account" not in self.st.d:
            acct = vz.Account()
            self.st.d.update(pickle_key=b64(secrets.token_bytes(32)), user_id=self.user_id,
                             device_id="BOT" + secrets.token_hex(8).upper())
            self.keep(acct)
            self.st.save()
        if "xwing_seed" not in self.st.d:  # E7; a bot from before E7 gets its key now
            self.st.d["xwing_seed"] = b64(secrets.token_bytes(32))
            self.st.save()
        acct = self.account()
        curve, ed = acct.curve25519_key.to_base64(), acct.ed25519_key.to_base64()
        xw = xwing_public(self.xwing_seed)
        keys = {"curve25519": curve, "ed25519": ed, "signature": acct.sign(device_signed(self.user_id, self.device_id, curve, ed)).to_base64()}
        if self.user_id.startswith("bot_"):  # a person's device publishes its key under v3 instead
            keys["xwing_key"] = xw
        self.upload(acct, keys)
        return {"user_id": self.user_id, "device_id": self.device_id, "code": device_code(self.user_id, self.device_id, curve, ed, xw)}

    @property
    def xwing_seed(self) -> bytes:
        return unb64(self.st.d["xwing_seed"], 32)

    def publish(self, acct: vz.Account, device_keys: dict | None = None) -> dict:
        """Uploads the account's unpublished keys, saved first: after a lost response or a crash
        their private halves are still here, and the next upload sends the same keys again."""
        sign = lambda k, v: {"key_id": k, "key": v.to_base64(), "signature": acct.sign(otk_signed(self.user_id, self.device_id, k, v.to_base64())).to_base64()}
        body = {"device_id": self.device_id, "one_time_keys": [sign(k, v) for k, v in acct.one_time_keys.items()]}
        for k, v in acct.fallback_key.items():
            body["fallback_key"] = sign(k, v)
        if device_keys:
            body["device_keys"] = device_keys
        self.keep(acct)
        self.st.save()
        r = self.s.call("POST", "/api/v1/keys/upload", body)
        acct.mark_keys_as_published()
        self.keep(acct)
        self.st.save()
        return r

    def upload(self, acct: vz.Account, device_keys: dict | None = None, low: int = OTK_TARGET) -> None:
        """Keeps a live fallback key on the server, and tops one-time keys up to OTK_TARGET once
        fewer than low are left (as engine.ts publishKeys)."""
        r = self.publish(acct, device_keys)
        if r.get("has_fallback_key") is False:  # none yet, or retired by the server
            acct.generate_fallback_key()
            r = self.publish(acct)
        count = r.get("one_time_key_count", 0)
        if count < low:
            acct.generate_one_time_keys(OTK_TARGET - count)
            self.publish(acct)

    # Trust: who may have this bot's room keys, and whose room keys it believes

    def observe(self, key: str, epoch: int | None, digest: str | None) -> bool:
        """Lists only move forward: older, forked at one epoch, or missing once seen is refused."""
        marks = self.st["marks"]
        seen = marks.get(key)
        if epoch is None:
            return seen is None
        if seen and seen["epoch"] > epoch:
            return False
        if seen and seen["epoch"] == epoch:
            if seen["digest"] != digest:
                seen["fork"] = True
            return not seen.get("fork")
        marks[key] = {"epoch": epoch, "digest": digest}
        return True

    def trusted_master(self, user: str, rec, tenant: str, sights: dict) -> tuple[str, set[str]] | None:
        """user's pinned (or, into sights, first-seen) self-bound master key, with the devices on
        its signed list if that list is the newest seen (else none); a key other than the pin is
        a change. None when the key is not trusted."""
        if not isinstance(rec, dict) or not isinstance(rec.get("version"), int) or rec["version"] < 1:
            return None
        key, ver = rec.get("master_key"), rec["version"]
        if not hybrid_verify(key, DOMAIN_MASTER, master_self_msg(tenant, user, key), rec.get("self_signature", "")):
            return None
        fp = fingerprint(key)
        k = f"{tenant}:{user}"
        pin = self.st["pins"].get(k)
        if k in self.st["changed"]:
            # A change waits for `accept`, whichever key the server shows next (the old one too).
            self.st["changed"][k] = fp if fp != pin else self.st["changed"][k]
            return None
        if pin is None:
            if sights.setdefault(user, fp) != fp:
                raise SystemExit(f"the key server showed two identities for {user} in one lookup; refusing")
        elif pin != fp:
            print(f"warning: {user}'s encryption identity changed; nothing is shared with them until `kybot.py accept {user}`", file=sys.stderr)
            self.st["changed"][k] = fp
            return None
        dl = rec.get("device_list")
        ids: list[str] = []
        if dl is not None:
            ids = dl.get("device_ids") if isinstance(dl, dict) else None
            if not isinstance(ids, list) or not all(isinstance(i, str) for i in ids) or not isinstance(dl.get("epoch"), int):
                return key, set()
            try:
                msg = device_list_msg(tenant, user, ver, dl["epoch"], ids)
            except ValueError:
                return key, set()
            if not hybrid_verify(key, DOMAIN_DEVICE_LIST, msg, dl.get("signature", "")):
                return key, set()
        ok = self.observe(f"dlh:{tenant}:{user}:{fp}:{ver}", dl and dl["epoch"], dl and phash("kymessages.device-list", *ids))
        return (key, set(ids) if ok and dl else set())

    def trusted_bot(self, bot: str, rec, owner_key: str, tenant: str) -> dict[str, dict] | None:
        """The devices on the newest list bot's owner signed with owner_key (their final key)."""
        if not isinstance(rec.get("version"), int) or not isinstance(rec.get("epoch"), int):
            return None
        devs = rec["devices"]
        if not all(isinstance(d, dict) and valid_key(d.get("curve25519")) and valid_key(d.get("ed25519")) and isinstance(d.get("device_id"), str)
                   and isinstance(d.get("xwing_key", ""), str) for d in devs):
            return None
        try:
            msg = bot_devices_msg(tenant, rec["owner_id"], rec["version"], bot, rec["epoch"], devs)
        except ValueError:
            return None
        valid = hybrid_verify(owner_key, bot_devices_domain(devs), msg, rec.get("signature", ""))
        flat = [v for d in devs for v in (d["device_id"], d["curve25519"], d["ed25519"], *([d["xwing_key"]] if "xwing_key" in d else []))]
        if not valid or not self.observe(f"blh:{tenant}:{bot}:{rec['owner_id']}:{fingerprint(owner_key)}", rec["epoch"], phash("kymessages.bot-devices", *flat)):
            return None
        return {d["device_id"]: d for d in devs}

    def check_device(self, user: str, d, staged: dict) -> dict | None:
        """d's self-signature verifies and its keys match the signed ones this bot kept (never re-pinned).
        A new pin goes into staged; only trusted_devices keeps it, once the user's identity vouches for d.
        `device_pins`, from earlier versions, also held keys nobody had signed: it is not read."""
        if not isinstance(d, dict) or not all(isinstance(d.get(k), str) for k in ("device_id", "curve25519", "ed25519", "signature")):
            return None
        if not ed_verify(d["ed25519"], device_signed(user, d["device_id"], d["curve25519"], d["ed25519"]), d["signature"]):
            return None
        k = f"{user}\n{d['device_id']}"
        pin = self.st["signed_device_pins"].get(k)
        if pin is not None and pin != [d["curve25519"], d["ed25519"]]:
            return None
        staged[k] = [d["curve25519"], d["ed25519"]]
        return {"user_id": user, "device_id": d["device_id"], "curve25519": d["curve25519"], "ed25519": d["ed25519"]}

    def trusted_devices(self, users: list[str], masters: dict | None = None, known: set | None = None) -> list[dict]:
        """Devices of users this bot trusts; masters, if given, gets each person's final master key,
        and known everyone with any device or identity.

        One stage-then-commit decision, the same rules as engine.ts `verifiedDevices` (spec §8):
        1. Every lookup batch is collected before anything is decided.
        2. Each user's final identity is the one master key every batch showed. A first-seen user
           shown two keys fails the lookup; a pinned user shown another key, or any record that
           does not verify, is blocked (a change waits for `accept`).
        3. Each user's final device list is the newest signed one seen for that identity, checked
           after every list seen has raised the mark: an older list counts for nothing, and a
           fork or a refused newest list trusts no device.
        4. A device is a recipient only when it is on its user's final list, cross-signed by the
           final key (a bot: on the owner's final bot list with the same keys), and matches its pin.
        5. Nothing is pinned or shared before 1-4.
        """
        users = list(dict.fromkeys(users))
        # 1. Collect.
        devices, bot_lists, records, tenant = {}, {}, {}, None
        for i in range(0, len(users), 100):
            batch = users[i:i + 100]
            q = self.s.call("POST", "/api/v1/keys/query", {"user_ids": batch})
            tenant = q.get("tenant_id")
            # The org is fixed at first contact: keys from another org are never this bot's peers.
            if not isinstance(tenant, str) or self.st.d.setdefault("tenant_id", tenant) != tenant:
                raise SystemExit("the key server answered for another organization; refusing")
            listed, bots, keys = q.get("devices"), q.get("bot_devices"), q.get("master_keys")
            for u in batch:
                d = listed.get(u) if isinstance(listed, dict) else None
                devices[u] = d if isinstance(d, list) else []
                if u.startswith("bot_"):
                    bot_lists[u] = bots.get(u) if isinstance(bots, dict) else None
            for u, rec in (keys.items() if isinstance(keys, dict) else ()):
                records.setdefault(u, []).append(rec)
        if tenant is None:
            return []
        if known is not None:
            known.update(u for u in users if devices[u] or u in records)

        # 2-3. Resolve each needed identity once, from every record seen.
        sights: dict[str, str] = {}
        finals: dict[str, tuple[str, set[str]] | None] = {}

        def resolve(u: str) -> tuple[str, set[str]] | None:
            if u not in finals:
                recs = records.get(u, [])
                # Every list raises the mark; only an identity problem blocks (a refused list still
                # answers the key, with no devices), so the newest list decides.
                seen = [self.trusted_master(u, rec, tenant, sights) for rec in recs]
                newest = max(recs, key=lambda r: (r.get("device_list") or {}).get("epoch", 0) if isinstance(r, dict) and isinstance(r.get("device_list"), dict) and isinstance(r["device_list"].get("epoch"), int) else 0, default=None)
                finals[u] = self.trusted_master(u, newest, tenant, sights) if seen and all(seen) else None
            return finals[u]

        # 4. Derive recipients from final state only.
        out, device_pins, owner_pins, pq_marks = [], {}, {}, {}
        for u in users:
            if u.startswith("bot_"):
                rec = bot_lists.get(u)
                if not isinstance(rec, dict) or not isinstance(rec.get("owner_id"), str) or not isinstance(rec.get("devices"), list):
                    continue
                # A bot's owner is pinned on first sight: no other member can vouch for it later.
                k = f"{tenant}:{u}"
                if self.st["bot_owners"].get(k, rec["owner_id"]) != rec["owner_id"]:
                    print(f"warning: the server names another owner for {u}; it gets nothing", file=sys.stderr)
                    continue
                owner = resolve(rec["owner_id"])
                vouched = owner and self.trusted_bot(u, rec, owner[0], tenant)
                if not vouched:
                    continue
                owner_pins[k] = rec["owner_id"]
                trust = lambda d, v=vouched: d["device_id"] in v and [v[d["device_id"]]["curve25519"], v[d["device_id"]]["ed25519"]] == [d["curve25519"], d["ed25519"]]
            else:
                m = resolve(u)
                if m is None:
                    continue
                if masters is not None:
                    masters[u] = m[0]
                trust = lambda d, m=m, u=u: d["device_id"] in m[1] and cross_signed(m[0], tenant, u, d)
            for d in devices[u]:
                if u == self.user_id and isinstance(d, dict) and d.get("device_id") == self.device_id:
                    continue
                staged: dict = {}
                t = self.check_device(u, d, staged)
                if not t or not trust(d):
                    continue
                # E7: the X-Wing key its cross-signature or its owner's list vouched for. A device
                # once seen with a key is no recipient without exactly that key (no downgrade).
                x = vouched[d["device_id"]].get("xwing_key") if u.startswith("bot_") else d.get("xwing_key")
                k = f"{u}\n{d['device_id']}"
                if self.st["pq_keys"].get(k, x) != x:
                    continue
                if x is not None:
                    pq_marks[k] = t["xwing"] = x
                out.append(t)
                device_pins.update(staged)

        # 5. Commit.
        for u, fp in sights.items():
            self.st["pins"][f"{tenant}:{u}"] = fp
        self.st["bot_owners"].update(owner_pins)
        self.st["signed_device_pins"].update(device_pins)
        self.st["pq_keys"].update(pq_marks)
        self.st.save()
        return out

    # Mailbox: room keys over Olm

    def olm_decrypt(self, curve: str, typ: int, body: str) -> bytes:
        sessions = self.st["olm"].setdefault(curve, [])
        msg = vz.AnyOlmMessage.from_parts(typ, unb64(body))
        for i, p in enumerate(sessions):
            s = vz.Session.from_pickle(p, self.st.key)
            try:
                plain = s.decrypt(msg)
            except Exception:
                continue
            sessions[i] = s.pickle(self.st.key)
            return plain
        if typ != 0:
            raise ValueError("no Olm session for this message")
        acct = self.account()
        s, plain = acct.create_inbound_session(vz.Curve25519PublicKey.from_base64(curve), msg.to_pre_key())
        self.keep(acct)
        sessions.append(s.pickle(self.st.key))
        return plain

    def awaiting_accept(self, u) -> bool:
        """u (or the owner vouching for bot u) has a changed identity waiting for `accept`."""
        return f"{self.st.d.get('tenant_id')}:{self.voucher(u)}" in self.st["changed"]

    def voucher(self, u):
        """Whose identity vouches for u: a bot's owner, or u."""
        return self.st["bot_owners"].get(f"{self.st.d.get('tenant_id')}:{u}") if isinstance(u, str) and u.startswith("bot_") else u

    def sync(self) -> list[str]:
        """Acknowledges only mail that was read or can never be: mail from a sender awaiting
        `accept` is kept, undecrypted, and read by the first sync after it. A failed request or
        state write stops before the ack."""
        got: list[str] = []
        after = 0
        while True:
            page = self.s.call("GET", f"/api/v1/to-device?device_id={urllib.parse.quote(self.device_id)}&after={after}")["messages"]
            # Each page moves past the last; mail kept for later is never fetched twice per sync.
            page = [m for m in page if isinstance(m, dict) and isinstance(m.get("id"), int) and m["id"] > after]
            if not page:
                break
            after = max(m["id"] for m in page)
            senders = sorted({m.get("sender_user_id") for m in page if isinstance(m.get("sender_user_id"), str)})
            masters: dict[str, str] = {}
            current = {(t["user_id"], t["device_id"], t["curve25519"]) for t in self.trusted_devices(senders, masters)}
            done = []
            for m in page:
                if self.awaiting_accept(m.get("sender_user_id")):
                    continue  # not decrypted, so its Olm session and one-time key wait too
                try:
                    sid = self.room_key(m, current, masters)
                    if sid:
                        got.append(sid)
                except Exception as e:  # mail that is itself bad or untrusted is dropped, as the browser does
                    print(f"refused mail {m['id']}: {e}", file=sys.stderr)
                done.append(m["id"])
            self.st.save()  # ratchets and keys before the ack
            if done:
                self.s.call("POST", "/api/v1/to-device/ack", {"device_id": self.device_id, "ids": done})
        self.upload(self.account(), low=OTK_TARGET // 2)
        return got

    def room_key(self, m: dict, current: set, masters: dict[str, str]) -> str | None:
        """The room key m carries, if its sender's device is on the sender's final signed list
        (current), or the mail is delayed: owner decision 28 Nov 2026, a device removed since may
        still deliver keys it sent while listed, by the cross-signature the server kept from send
        time, which must verify under the sender's final master key (masters). An honest server
        takes no new mail from a device off its list, so fresh mail through this path needs a
        hostile server holding a removed device's keys: the accepted residual risk."""
        if m.get("type") != ROOM_KEY_TYPE:
            raise ValueError("unknown mail type")
        c = json.loads(m["content"])
        sk = m.get("sender_keys") or {}
        sender = self.check_device(m["sender_user_id"], sk, {}) if sk.get("device_id") == m.get("sender_device_id") else None
        if not sender or c.get("algorithm") != "olm.v1" or c.get("sender_key") != sender["curve25519"] or c.get("type") not in (0, 1):
            raise ValueError("mail from an unverified device")
        p = json.loads(self.olm_decrypt(sender["curve25519"], c["type"], c["body"]))
        u = sender["user_id"]
        if (u, sender["device_id"], sender["curve25519"]) not in current and not (
                u in masters and isinstance(sk.get("master_signature"), str)
                and cross_signed(masters[u], self.st.d["tenant_id"], u, sk)):
            raise ValueError("room key from a device nobody vouches for")
        acct = self.account()
        me = (self.user_id, self.device_id, acct.ed25519_key.to_base64())
        if p.get("type") not in (ROOM_KEY_TYPE, ROOM_KEY_TYPE_V2) or (p.get("sender_user_id"), p.get("sender_device_id"), p.get("sender_ed25519")) != (sender["user_id"], sender["device_id"], sender["ed25519"]) \
                or (p.get("recipient_user_id"), p.get("recipient_device_id"), p.get("recipient_ed25519")) != me:
            raise ValueError("room key addressed elsewhere")
        k = p["content"]
        if k.get("device_id") != sender["device_id"] or not isinstance(k.get("room_id"), str) or not isinstance(k.get("session_id"), str):
            raise ValueError("malformed room key")
        # As the browser (Daybreak DB-M1): this bot must be a member of the key's room. The sender
        # may have left since sending.
        try:
            room = self.s.call("GET", f"/api/v1/rooms/{urllib.parse.quote(k['room_id'])}")
        except SystemExit as e:  # a room this bot is not in answers 404: refused, not retried
            if ": HTTP 404 " in str(e) or ": HTTP 403 " in str(e):
                raise ValueError("room key from outside its room") from None
            raise
        members = [x["user_id"] for x in room.get("members", [])]
        if self.user_id not in members:
            raise ValueError("room key from outside its room")
        if p["type"] == ROOM_KEY_TYPE_V2:
            if not isinstance(k.get("sealed_session_key"), str):
                raise ValueError("malformed room key")
            info = room_key_info(sender["user_id"], sender["device_id"], sender["curve25519"], self.user_id, self.device_id, k["room_id"], k["session_id"])
            try:
                session_key = xwing_open(self.xwing_seed, info, k["sealed_session_key"]).decode()
            except Exception:
                raise ValueError("room key does not open") from None
        elif isinstance(k.get("session_key"), str):
            session_key = k["session_key"]
        else:
            raise ValueError("malformed room key")
        ig = vz.InboundGroupSession(vz.SessionKey(session_key))
        if ig.session_id != k["session_id"]:
            raise ValueError("room key does not match its session")
        slot = f"{sender['curve25519']}\n{k['session_id']}"
        known = self.st["inbound"].get(slot)
        if known and (known["room_id"], known["user"], known["device"]) != (k["room_id"], sender["user_id"], sender["device_id"]):
            raise ValueError("a session is bound to its first sender and room")
        if not known or ig.first_known_index < known["first_index"]:
            self.st["inbound"][slot] = {"pickle": ig.pickle(self.st.key), "room_id": k["room_id"], "user": sender["user_id"],
                                       "device": sender["device_id"], "first_index": ig.first_known_index}
        return k["session_id"]

    # Messages

    def _inner(self, m: dict, body: str) -> tuple[dict | None, str | None, str | None]:
        """Decrypts one envelope of m: (inner, replay slot, error). Claims nothing."""
        env = json.loads(body)
        if not isinstance(env, dict):
            return None, None, "damaged"
        rec = self.st["inbound"].get(f"{env.get('sender_key')}\n{env.get('session_id')}")
        if not rec:
            return None, None, "waiting for this message's key (run sync)"
        if (rec["user"], rec["device"], rec["room_id"]) != (m.get("sender_id"), env.get("device_id"), m.get("room_id")):
            return None, None, "this message did not come from the device it names, or belongs to another room"
        try:
            dec = vz.InboundGroupSession.from_pickle(rec["pickle"], self.st.key).decrypt(vz.MegolmMessage.from_base64(env["ciphertext"]))
        except Exception:
            return None, None, "could not be decrypted"
        inner = json.loads(dec.plaintext)
        if not isinstance(inner, dict) or not isinstance(inner.get("body", ""), str):
            return None, None, "damaged"
        if inner.get("room_id") != m.get("room_id") or (inner.get("type") == "edit" and inner.get("message_id") != m.get("id")):
            return None, None, "encrypted for another room or message"
        return inner, f"{env['sender_key']}\n{env['session_id']}\n{dec.message_index}", None

    def opened(self, m: dict) -> tuple[dict, list[dict]]:
        """One stored message, decrypted and checked as the browser checks it, with its file
        descriptors. Any failure is this message's error alone."""
        base = {"id": m.get("id"), "room_id": m.get("room_id"), "sender_id": m.get("sender_id")}
        version = f"{m.get('room_id')}\n{m.get('sender_id')}\n{m.get('id')}"  # as in the browser
        if m.get("encoding") != "e2ee_room_v1":
            # An unencrypted copy counts as the original: it never stands in for an edit seen before.
            if m.get("encoding") == "plain_v1" and version in self.st["revisions"]:
                return {**base, "error": OLDER}, []
            return {**base, "encrypted": False, "body": m.get("body", "")}, []
        try:
            inner, slot, err = self._inner(m, m["body"])
            if err:
                return {**base, "error": err}, []
            n = revision_of(inner)
            files, missing = inner.get("files"), {}
            orig = inner.get("original")
            if inner.get("type") == "edit" and "original" in inner and not original_ok(orig):
                return {**base, "error": "damaged"}, []
            if inner.get("type") == "edit" and orig and orig["kind"] == "e5" and orig["files"]:
                # An E5 edit seals no file keys: they are in the message's first envelope, which
                # must be this sender's message with the ref and file count the edit names. The server
                # sent it along: one missing or not fitting costs the files, but the edit, its
                # sender's own, counts all the same, so no older version is shown after it.
                first, _, err = self._inner(m, m.get("original_body") or "null")
                if err or first.get("type") == "edit" or first.get("ref") != orig.get("ref") or not isinstance(first.get("files"), list) or len(first["files"]) != orig["files"]:
                    files, missing = None, {"error": "this message's files are not available"}
                else:
                    files = first["files"]
            if files is not None and not isinstance(files, list):
                return {**base, "error": "damaged"}, []
            descs = [f for f in files or [] if isinstance(f, dict) and isinstance(f.get("attachment_id"), str)]
            if self.st["seen"].get(slot, m.get("id")) != m.get("id"):
                return {**base, "error": "a replay of another message"}, []
            # Room keys come only from trusted devices here, so every version is proven.
            ct = json.loads(m["body"])["ciphertext"]
            show, kept = version_after(self.st["revisions"].get(version), n, hashlib.sha256(base64.b64decode(ct + "=" * (-len(ct) % 4))).hexdigest())
            if not show:
                return {**base, "error": OLDER}, []
            named = {a.get("id") for a in m.get("attachments") or [] if isinstance(a, dict)}
            out = {**base, "encrypted": True, "type": inner.get("type"), "body": inner.get("body", ""), **missing}
            if descs:
                out["files"] = [{"attachment_id": f["attachment_id"], "name": f.get("name"), "mime_type": f.get("mime_type"),
                                 "size": f.get("size"), "available": f["attachment_id"] in named} for f in descs]
            # Last, and together: a damaged or refused version counts for nothing and takes no index.
            self.st["seen"][slot] = m.get("id")
            if kept:
                self.st["revisions"][version] = kept
            return out, descs
        except (KeyError, ValueError, TypeError, AttributeError, RecursionError):  # RecursionError: deeply nested JSON
            return {**base, "error": "damaged"}, []

    def open(self, m: dict) -> dict:
        return self.opened(m)[0]

    def read(self, room: str, limit: int) -> list[dict]:
        page = self.s.call("GET", f"/api/v1/rooms/{urllib.parse.quote(room)}/messages?limit={limit}")
        out = [self.open(m) for m in page.get("messages", []) if isinstance(m, dict)]
        self.st.save()
        return out

    def outbound(self, room: str, members: list[str], targets: list[dict]) -> vz.GroupSession:
        out = self.st["outbound"].get(room)
        if out:
            g = vz.GroupSession.from_pickle(out["pickle"], self.st.key)
            current = {f"{t['user_id']}\n{t['device_id']}": shared_tag(t) for t in targets}
            gone = any(k.split("\n")[0] not in members or current.get(k) != v for k, v in out["shared"].items())
            if not gone and g.message_index < ROTATE_AFTER_MESSAGES and time.time() - out["created"] < ROTATE_AFTER_S:
                return g
        g = vz.GroupSession()
        self.st["outbound"][room] = {"pickle": g.pickle(self.st.key), "created": time.time(), "shared": {}}
        # This bot reads its own messages too.
        own = vz.InboundGroupSession(g.session_key)
        self.st["inbound"][f"{self.account().curve25519_key.to_base64()}\n{g.session_id}"] = {
            "pickle": own.pickle(self.st.key), "room_id": room, "user": self.user_id, "device": self.device_id, "first_index": own.first_known_index}
        return g

    def share(self, room: str, g: vz.GroupSession, targets: list[dict]) -> None:
        out = self.st["outbound"][room]
        todo = [t for t in targets if out["shared"].get(f"{t['user_id']}\n{t['device_id']}") != shared_tag(t)]
        missing = [t for t in todo if not self.st["olm"].get(t["curve25519"])]
        acct = self.account()
        for i in range(0, len(missing), 100):  # the server's claim limit, as the browser batches
            byd = {(t["user_id"], t["device_id"]): t for t in missing[i:i + 100]}
            for c in self.s.call("POST", "/api/v1/keys/claim", {"devices": [{"user_id": u, "device_id": d} for u, d in byd]})["keys"]:
                t = byd.get((c.get("user_id"), c.get("device_id"))) if isinstance(c, dict) else None
                if not t or not all(isinstance(c.get(k), str) for k in ("key_id", "key", "signature")) \
                        or not ed_verify(t["ed25519"], otk_signed(t["user_id"], t["device_id"], c["key_id"], c["key"]), c["signature"]):
                    continue
                try:
                    s = acct.create_outbound_session(vz.Curve25519PublicKey.from_base64(t["curve25519"]), vz.Curve25519PublicKey.from_base64(c["key"]))
                except Exception:
                    continue  # a signed key the crypto core refuses skips only that device, as the browser
                self.st["olm"].setdefault(t["curve25519"], []).append(s.pickle(self.st.key))
        acct = self.account()
        content = {"room_id": room, "session_id": g.session_id, "session_key": g.session_key.to_base64(), "device_id": self.device_id}
        me = acct.curve25519_key.to_base64()
        msgs = []
        for t in todo:
            pickles = self.st["olm"].get(t["curve25519"])
            if not pickles:
                continue  # no one-time key left: it gets the key next time
            s = vz.Session.from_pickle(pickles[-1], self.st.key)
            payload = {"type": ROOM_KEY_TYPE, "sender_user_id": self.user_id, "sender_device_id": self.device_id, "sender_ed25519": acct.ed25519_key.to_base64(),
                       "recipient_user_id": t["user_id"], "recipient_device_id": t["device_id"], "recipient_ed25519": t["ed25519"], "content": content}
            if t.get("xwing"):  # E7: only the sealed form travels to a device with an X-Wing key
                info = room_key_info(self.user_id, self.device_id, me, t["user_id"], t["device_id"], room, g.session_id)
                payload |= {"type": ROOM_KEY_TYPE_V2, "content": {"room_id": room, "session_id": g.session_id, "device_id": self.device_id,
                                                                  "sealed_session_key": xwing_seal(t["xwing"], info, content["session_key"].encode())}}
            typ, ct = s.encrypt(json.dumps(payload).encode()).to_parts()
            pickles[-1] = s.pickle(self.st.key)
            msgs.append(({"user_id": t["user_id"], "device_id": t["device_id"], "type": ROOM_KEY_TYPE,
                          "content": json.dumps({"algorithm": "olm.v1", "sender_key": acct.curve25519_key.to_base64(), "type": typ, "body": b64(ct)})}, t))
        self.st.save()  # ratchets before anything leaves
        for i in range(0, len(msgs), 100):
            batch = msgs[i:i + 100]
            self.s.call("PUT", "/api/v1/to-device", {"device_id": self.device_id, "messages": [m for m, _ in batch]})
            # Shared only once delivered: a failed send is sent again next time.
            for _, t in batch:
                out["shared"][f"{t['user_id']}\n{t['device_id']}"] = shared_tag(t)
            self.st.save()

    def send(self, room: str, text: str, file: str | None = None) -> dict:
        if len(text.encode()) > MAX_MESSAGE_BYTES:
            raise SystemExit("message is too long (16 KiB at most)")
        ref = "ref_" + uuid.uuid4().hex
        files, att_ids = [], []
        if file:
            with open(file, "rb") as f:
                data = f.read()
            ct, desc = encrypt_blob(data)
            # An ID as long as the server's, so the size below is right; replaced after the upload.
            desc.update(attachment_id="att_" + str(uuid.uuid4()), name=os.path.basename(file), mime_type="application/octet-stream")
            files.append(desc)
        inner = {"room_id": room, "type": "attachment" if files else "text", "body": text, "files": files, "ref": ref}
        # The server takes envelopes up to 48 KiB; checked before any key is shared or ratchet spent.
        plain = json.dumps(inner, ensure_ascii=False).encode()  # UTF-8, as the browser measures it
        if len(plain) > MAX_INNER_BYTES:
            raise SystemExit("too much to send in one message")
        members = [m["user_id"] for m in self.s.call("GET", f"/api/v1/rooms/{urllib.parse.quote(room)}").get("members", [])]
        known: set[str] = set()
        targets = self.trusted_devices(sorted(set(members) | {self.user_id}), known=known)
        g = self.outbound(room, members, targets)
        self.share(room, g, targets)
        # Without the key now, nobody else could ever read it: a later key does not open it.
        others = {u for u in members if u != self.user_id}
        if others and not any(k.split("\n")[0] in others for k in self.st["outbound"][room]["shared"]):
            changed = [u for u in sorted(others) if self.awaiting_accept(u)]
            if changed:
                u = self.voucher(changed[0])
                raise SystemExit(f"not sent: the encryption identity of {u} changed; once the change is confirmed with them, run `kybot.py accept {u}` and send again")
            if not known & others and not all(u.startswith("bot_") for u in others):
                raise SystemExit("not sent: nobody else in this room has opened the chat app yet; send it again when someone has")
            raise SystemExit("not sent: nobody else in this room has a device that can receive encrypted messages right now; try again later")
        if file:  # only now, so a refused message leaves no upload behind
            files[0]["attachment_id"] = self.upload_ciphertext(room, ct)
            att_ids.append(files[0]["attachment_id"])
            plain = json.dumps(inner, ensure_ascii=False).encode()
        ciphertext = g.encrypt(plain).to_base64()
        self.st["outbound"][room]["pickle"] = g.pickle(self.st.key)
        self.st.save()
        env = {"alg": "megolm.v1", "sender_key": self.account().curve25519_key.to_base64(), "device_id": self.device_id, "session_id": g.session_id, "ciphertext": ciphertext}
        return self.s.call("POST", f"/api/v1/rooms/{urllib.parse.quote(room)}/messages",
                           {"body": json.dumps(env), "encoding": "e2ee_room_v1", "idempotency_key": ref, "attachment_ids": att_ids})["message"]

    def upload_ciphertext(self, room: str, ct: bytes) -> str:
        boundary = "kybot" + secrets.token_hex(12)
        body = (f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"encrypted.bin\"\r\n"
                f"Content-Type: application/octet-stream\r\n\r\n").encode() + ct + f"\r\n--{boundary}--\r\n".encode()
        r = self.s.call("POST", f"/api/v1/rooms/{urllib.parse.quote(room)}/attachments?encrypted=1", raw=body, ctype=f"multipart/form-data; boundary={boundary}")
        return r["attachment"]["id"]

    def download(self, room: str, message_id: str, att: str) -> bytes:
        m = self.s.call("GET", f"/api/v1/rooms/{urllib.parse.quote(room)}/messages/{urllib.parse.quote(message_id)}")["message"]
        opened, descs = self.opened(m)
        if "error" in opened:
            raise SystemExit(opened["error"])
        d = next((f for f in descs if f["attachment_id"] == att), None)
        if not d or att not in {a.get("id") for a in m.get("attachments") or []} or not isinstance(d.get("ciphertext_size"), int) or d["ciphertext_size"] > MAX_CIPHERTEXT:
            raise SystemExit("this message names no such file")
        return decrypt_blob(self.s.get_bytes(f"/api/v1/attachments/{urllib.parse.quote(att)}", d["ciphertext_size"]), d)

    def accept(self, user: str) -> None:
        """Accept a member's changed identity (after checking it with them out of band)."""
        for k in [k for k in self.st["changed"] if k.endswith(":" + user)]:
            self.st["pins"][k] = self.st["changed"].pop(k)
        self.st.save()


def main(argv: list[str] | None = None) -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--state", default=os.environ.get("KYBOT_STATE", os.path.expanduser("~/.kymessages-bot.json")))
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("init")
    sub.add_parser("sync")
    r = sub.add_parser("read")
    r.add_argument("room")
    r.add_argument("--limit", type=int, default=50)
    s = sub.add_parser("send")
    s.add_argument("room")
    s.add_argument("text")
    s.add_argument("--file")
    d = sub.add_parser("download")
    for a in ("room", "message", "attachment", "out"):
        d.add_argument(a)
    sub.add_parser("decrypt")
    a = sub.add_parser("accept")
    a.add_argument("user")
    args = ap.parse_args(argv)
    if args.cmd == "read" and not 1 <= args.limit <= 100:
        ap.error("--limit must be 1 to 100 (the server's page limit)")
    url, token = os.environ.get("KYMESSAGES_SERVER_URL"), os.environ.get("KYMESSAGES_ACCESS_TOKEN")
    if not url or not token:
        raise SystemExit("set KYMESSAGES_SERVER_URL and KYMESSAGES_ACCESS_TOKEN (a kybot_ token)")
    # One command at a time per state file: a sync and a send must not overwrite each other's keys.
    lock = os.open(args.state + ".lock", os.O_WRONLY | os.O_CREAT, 0o600)
    fcntl.flock(lock, fcntl.LOCK_EX)
    bot = Bot(Server(url, token), State(args.state))
    if args.cmd != "init" and "account" not in bot.st.d:
        raise SystemExit("run `kybot.py init` first")
    if args.cmd == "init":
        out = bot.init()
        print(json.dumps(out))
        print(f"Ask your owner to vouch for device {out['device_id']} in KyMessages (Your bots) and check that it shows the code {out['code']}.", file=sys.stderr)
    elif args.cmd == "sync":
        print(json.dumps({"sessions": bot.sync()}))
    elif args.cmd == "read":
        bot.sync()
        for m in bot.read(args.room, args.limit):
            print(json.dumps(m))
    elif args.cmd == "send":
        print(json.dumps(bot.send(args.room, args.text, args.file)))
    elif args.cmd == "download":
        bot.sync()
        data = bot.download(args.room, args.message, args.attachment)
        fd = os.open(args.out, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "wb") as f:
            f.write(data)
    elif args.cmd == "decrypt":
        bot.sync()
        print(json.dumps(bot.open(json.load(sys.stdin))))
        bot.st.save()
    elif args.cmd == "accept":
        bot.accept(args.user)


if __name__ == "__main__":
    main()
