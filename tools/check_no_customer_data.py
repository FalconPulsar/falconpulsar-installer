#!/usr/bin/env python3
"""
Fail the build if a real customer's identifiers reach a tracked file.

Why this exists: this repository carried a pilot customer's field-site names, the PLC
model at each and the production MQTT topic root, across fixtures and production source.
It is public now, so this guard keeps them from returning.

It scans tracked files only, so testing against real data locally stays possible — the
guard fires the moment such a file is staged for commit.

WHY THE TOKENS ARE KEYED, NOT HASHED OR ENCODED
-----------------------------------------------
An earlier version carried the identifiers base64-encoded, which made this file a
readable roster of them. The next carried plain SHA-256 digests. A digest cannot be read
back, but it can be guessed: there are only four billion IPv4 addresses, and a site code
of a few letters or a word from a dictionary is found just as fast. Anyone could hash
every candidate and compare, so in a public repository the digests gave the values away.

The lists below are therefore keyed: each entry is HMAC-SHA256 of the old digest under a
secret key (FP_GUARD_KEY) that is not in the repository. Without the key an entry cannot
be tested against a guess, so the file discloses nothing. With it the guard can still
ANSWER "is this token one of the forbidden ones?".

    FP_GUARD_KEY set      every check runs. A key that is not the one the lists were made
                          with is an error, not a silent pass.
    FP_GUARD_KEY absent   the keyed lists are skipped with a one-line notice and the rest
                          still runs, so a fork or an outside pull request (which gets no
                          secrets) is not blocked.
    FP_GUARD_REQUIRE_KEY=1  an absent key is an error. CI sets it on this repository's own
                          pushes, so a missing or deleted secret cannot pass unnoticed.

Matching is token-exact rather than substring: text is split into word tokens and each is
tested. That is why names are split on underscores too: "site01_plc1" is checked as the
tokens "site01" and "plc1", not as one string.

Nothing in this file or its CI job names a customer or an internal host, in clear text
or encoded. The self-tests use made-up values and a test key (--self-test, and the
canaries in the workflow, whose plain digests are added for that run only through
FP_GUARD_EXTRA_DIGESTS).

To add an entry (needs the key):
    python3 tools/check_no_customer_data.py --keyed-entry   # reads the value on stdin

Run:  python3 tools/check_no_customer_data.py
      python3 tools/check_no_customer_data.py --self-test
CI:   see .github/workflows/no-customer-data.yml
"""
import hashlib
import hmac
import os
import re
import subprocess
import sys

# The distinctive identifiers, keyed (see above). Useless without FP_GUARD_KEY.
_KEYED_NAMES = {
    "0a87c375d0ec2ceaafa3237361dd94ce",
    "13d5b4db58e0ce6bd609efd6cf5d184a",
    "29157907e515b7396dd1d5a4bf26bec7",
    "62f12ecf9e47251c6807b710dc47d1f4",
    "64370dade6e857c6a80a46ad74bff141",
    "77be120a745b657eb0615abac38e2296",
    "7fe8f9ca6ba84155c5eb6eefcfda95d9",
    "a7a7698166c511bd9447109b104dc28c",
    "ac5a0525ce23ffc81a34fc4fcd7bc33f",
    "e887655b5ab7fe0be164fb555181ac6b",
}

# The shortest listed identifier is three characters, and nothing shorter is listed. A
# digest match is exact, so a short token cannot fire on ordinary code; it only fires on
# a listed name. The minimum was 4, which made a listed three-letter code invisible: it
# sat in tests and in a user-facing sentence while this check passed.
_MIN_TOKEN = 3

# These four are ordinary English words as well as site names, so a token match would fire
# on prose and on this project's maritime icon registry. They are only reported in
# series-path shape — followed by _ or @. Left in cleartext deliberately: as English words
# they disclose essentially nothing, and the context requirement cannot survive hashing.
_AMBIGUOUS = ["crane", "independence", "trenton", "reeves"]
_PATH_SHAPED = [
    (re.compile(r"(?<![A-Za-z])" + w + r"(?=[_@])", re.IGNORECASE), "field site (path-shaped)")
    for w in _AMBIGUOUS
]

# Specific internal hosts, keyed like the names. Deliberately NOT all of RFC1918:
# flagging 192.168.1.100 in an ordinary datasource example is noise, and noisy guards get
# switched off.
_KEYED_ADDRESSES = {
    "38a2d3402574e3979e0df8208d37239a",
    "740f037fc4d884949d9a5d6b162c440d",
    "cce17c1abbce16db449f040ed5e9f6af",
}
# Proves the key is the one the lists were made with: a wrong key would match nothing
# and pass every file.
_KEY_CHECK = "616627c7edcc5af25e829618a2389219"
_ADDRESS_RE = re.compile(r"(?<![\d.])\d{1,3}(?:\.\d{1,3}){3}(?![\d.])")

# Plain digests (sha256(value)[:16]) added for one run, comma-separated, for the CI
# self-test's synthetic canaries. They count as names and as addresses alike, and need no
# key. Never put a real value's digest here or anywhere else: that is what the key is for.
_EXTRA = {x.strip() for x in os.environ.get("FP_GUARD_EXTRA_DIGESTS", "").split(",") if x.strip()}

# Vendor and product names that are NOT customer data and must never be scrubbed:
# ab-rockwel / ab-ethernetip are Allen-Bradley Rockwell driver names. A previous scrub
# rewrote ab-rockwel to beta-rockwel believing 'ab' was a tenant code, and updated a token
# assertion to expect the corrupted spelling — so it passed while being wrong.
ALLOWED_SUBSTRINGS = ("ab-rockwel", "ab-ethernetip", "anthropic-beta")

_TOKEN_RE = re.compile(r"[A-Za-z0-9]+")


def tracked_files():
    out = subprocess.run(["git", "ls-files"], capture_output=True, text=True, check=True).stdout
    return [f for f in out.splitlines() if f]


def _plain(value):
    return hashlib.sha256(value.encode()).hexdigest()[:16]


def _keyed(key, plain_digest):
    return hmac.new(key, plain_digest.encode(), hashlib.sha256).hexdigest()[:32]


def scan(text, key=None, names=None, addresses=None, extra=None):
    """Yield (kind, matched_text, offset) for anything forbidden.

    key is the secret as bytes, or None to skip the keyed lists. names and addresses
    default to this file's lists; the self-test passes its own.
    """
    names = _KEYED_NAMES if names is None else names
    addresses = _KEYED_ADDRESSES if addresses is None else addresses
    extra = _EXTRA if extra is None else extra
    for m in _TOKEN_RE.finditer(text):
        tok = m.group(0)
        if len(tok) < _MIN_TOKEN:
            continue
        d = _plain(tok.lower())
        if d in extra or (key is not None and _keyed(key, d) in names):
            yield "customer identifier", tok, m.start()
    for pat, what in _PATH_SHAPED:
        for m in pat.finditer(text):
            yield what, m.group(0), m.start()
    for m in _ADDRESS_RE.finditer(text):
        d = _plain(m.group(0))
        if d in extra or (key is not None and _keyed(key, d) in addresses):
            yield "internal address (known)", m.group(0), m.start()


def load_key():
    """Return (key or None, exit code or None). Prints why when there is no usable key."""
    raw = os.environ.get("FP_GUARD_KEY", "").strip()
    if not raw:
        if os.environ.get("FP_GUARD_REQUIRE_KEY", "") == "1":
            print("FP_GUARD_KEY is not set and FP_GUARD_REQUIRE_KEY=1: the keyed lists "
                  "cannot be checked, so this run fails instead of passing without them.",
                  file=sys.stderr)
            return None, 2
        print(f"notice: FP_GUARD_KEY is not set, so {len(_KEYED_NAMES)} keyed names and "
              f"{len(_KEYED_ADDRESSES)} keyed addresses were not checked; the other checks ran.")
        return None, None
    key = raw.encode()
    if _keyed(key, "fp-guard-key-check") != _KEY_CHECK:
        print("FP_GUARD_KEY is not the key these lists were made with. A wrong key matches "
              "nothing, so this run fails instead of passing.", file=sys.stderr)
        return None, 2
    return key, None


def self_test():
    """Prove each path still fires, with made-up values and a test key."""
    key = b"fp-guard-self-test-key"
    name, short, addr = "fpguardcanary", "qzx", "192.0.2.77"
    names = {_keyed(key, _plain(name)), _keyed(key, _plain(short))}
    addresses = {_keyed(key, _plain(addr))}
    text = f"series: h2s_{name}_QZX@line1\nendpoint: opc.tcp://{addr}:4840\n"

    def found(k):
        return sorted(tok for _, tok, _ in scan(text, key=k, names=names, addresses=addresses, extra=set()))

    checks = [
        ("the test key finds the keyed name, the short name in upper case and the address",
         found(key) == sorted([name, "QZX", addr])),
        ("another key finds none of them", found(b"some-other-key") == []),
        ("no key finds none of them", found(None) == []),
        ("a path-shaped word is found with no key",
         [w for w, _, _ in scan(_AMBIGUOUS[0] + "_1@line1", key=None, names=set(), addresses=set(), extra=set())]
         == ["field site (path-shaped)"]),
        ("a plain canary digest is found with no key",
         [t for _, t, _ in scan("x " + name, key=None, names=set(), addresses=set(), extra={_plain(name)})] == [name]),
        ("the lists are held and are keyed",
         len(_KEYED_NAMES) >= 10 and len(_KEYED_ADDRESSES) >= 3 and _MIN_TOKEN <= 3
         and all(len(x) == 32 for x in _KEYED_NAMES | _KEYED_ADDRESSES)),
    ]
    for label, ok in checks:
        print(("ok    " if ok else "FAIL  ") + label)
    return 0 if all(ok for _, ok in checks) else 1


def main():
    if "--self-test" in sys.argv[1:]:
        return self_test()
    key, rc = load_key()
    if rc is not None:
        return rc
    if "--keyed-entry" in sys.argv[1:]:
        if key is None:
            print("--keyed-entry needs FP_GUARD_KEY", file=sys.stderr)
            return 2
        value = sys.stdin.readline().strip()
        print(_keyed(key, _plain(value if _ADDRESS_RE.fullmatch(value) else value.lower())))
        return 0
    violations = []
    for path in tracked_files():
        # Both files must reference the machinery to do their job.
        if path in ("tools/check_no_customer_data.py",
                    ".github/workflows/no-customer-data.yml"):
            continue
        try:
            with open(path, encoding="utf-8", errors="replace") as fh:
                text = fh.read()
        except (OSError, IsADirectoryError):
            continue
        if "\0" in text[:8000]:
            continue
        lines = text.splitlines()
        for what, tok, off in scan(text, key=key):
            line_no = text.count("\n", 0, off) + 1
            line = lines[line_no - 1] if line_no <= len(lines) else ""
            if any(a in line for a in ALLOWED_SUBSTRINGS):
                continue
            violations.append((path, line_no, what, tok))

    if violations:
        print("Customer identifiers found in tracked files:\n", file=sys.stderr)
        for path, line_no, what, tok in violations[:50]:
            print(f"  {path}:{line_no}  {tok!r}  ({what})", file=sys.stderr)
        if len(violations) > 50:
            print(f"  ... and {len(violations) - 50} more", file=sys.stderr)
        print(
            "\nThese repositories are, or will be, published. Replace these with synthetic\n"
            "values before committing.\n"
            "Use the synthetic vocabulary: site01/site02, plc, @plant1, @line1, /plant/.",
            file=sys.stderr,
        )
        return 1

    scope = "" if key is not None else " (keyed lists not checked)"
    print(f"OK — no customer identifiers in {len(tracked_files())} tracked files{scope}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
