#!/usr/bin/env python3
"""End-to-end functional test of a mailcow deployment (converted by lucy).

Checks: web UI, admin login, domain + mailbox creation through the API,
container status through dockerapi (Docker-API emulation), SMTP submission
with auth (587), inbound SMTP (25), IMAP retrieval (993), rspamd scanning,
SOGo login page.

usage: mailcow_e2e.py <host> [admin-password]
"""
import http.cookiejar
import imaplib
import json
import re
import smtplib
import ssl
import sys
import time
import urllib.parse
import urllib.request
import urllib.error
import uuid
import email.utils
from email.message import EmailMessage

HOST = sys.argv[1]
ADMIN_PASS = sys.argv[2] if len(sys.argv) > 2 else "moohoo"
BASE = f"https://{HOST}"
DOMAIN = "lucy.test"
USER = f"tester@{DOMAIN}"
USER2 = f"rcpt@{DOMAIN}"
PASS = "Lucy-Test-Pass-2026!"

ctx = ssl.create_default_context()
ctx.check_hostname = False
ctx.verify_mode = ssl.CERT_NONE
jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPSHandler(context=ctx), urllib.request.HTTPCookieProcessor(jar))
results = []


def check(name, ok, detail=""):
    results.append((name, ok))
    print(f"[{'PASS' if ok else 'FAIL'}] {name}" + (f" - {detail}" if detail else ""), flush=True)
    return ok


def get(path):
    with opener.open(BASE + path, timeout=30) as r:
        return r.status, r.read().decode("utf-8", "replace")


def post(path, data):
    body = urllib.parse.urlencode(data).encode()
    req = urllib.request.Request(BASE + path, data=body, headers={"Content-Type": "application/x-www-form-urlencoded"})
    try:
        with opener.open(req, timeout=60) as r:
            return r.status, r.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode("utf-8", "replace")


def csrf(page="/admin/dashboard"):
    _, html = get(page)
    m = re.search(r"csrf_token\s*[:=]\s*'([0-9a-f]+)'", html) or re.search(r'value="([0-9a-f]{64})"', html)
    return m.group(1) if m else ""


def api_add(what, attr):
    tok = csrf()
    st, body = post(f"/api/v1/add/{what}", {"attr": json.dumps(attr), "csrf_token": tok})
    return body


# 1. web UI
st, html = get("/")
check("web UI reachable", st == 200 and "mail UI" in html)

# 2. admin login
tok = csrf("/admin/")
st, html = post("/admin/", {"login_user": "admin", "pass_user": ADMIN_PASS, "csrf_token": tok})
st, dash = get("/admin/dashboard")
st, me = get("/api/v1/get/status/version")
check("admin login", st == 200 and "version" in me, me[:80])

# 3. domain + mailboxes
r = api_add("domain", {"domain": DOMAIN, "description": "lucy test", "aliases": 100, "mailboxes": 100, "defquota": 1024,
                       "maxquota": 4096, "quota": 10240, "active": 1, "restart_sogo": 1, "rl_value": "", "rl_frame": "s",
                       "backupmx": 0, "relay_all_recipients": 0})
check("create domain via API", "success" in r or "domain_exists" in r, r[:160])
for addr in (USER, USER2):
    local = addr.split("@")[0]
    r = api_add("mailbox", {"local_part": local, "domain": DOMAIN, "name": local, "quota": 1024, "password": PASS,
                            "password2": PASS, "active": 1, "force_pw_update": 0, "tls_enforce_in": 0, "tls_enforce_out": 0})
    check(f"create mailbox {addr}", "success" in r or "object_exists" in r, r[:160])

st, body = get(f"/api/v1/get/mailbox/{USER}")
check("mailbox visible in API", USER in body)

# 4. container status via dockerapi (needs the Docker-API emulation)
st, body = get("/api/v1/get/status/containers")
try:
    cs = json.loads(body)
    running = [k for k, v in cs.items() if (v.get("state") or v.get("State") or "") == "running"]
    check("dockerapi lists containers", len(cs) >= 15, f"{len(running)}/{len(cs)} running")
except ValueError:
    check("dockerapi lists containers", False, body[:200])

# 5. SMTP submission (587, STARTTLS, AUTH)
token = uuid.uuid4().hex
msg = EmailMessage()
msg["From"], msg["To"], msg["Subject"] = USER, USER2, f"lucy submission test {token}"
msg.set_content(f"hello from lucy {token}\n")
try:
    with smtplib.SMTP(HOST, 587, timeout=60) as s:
        s.starttls(context=ctx)
        s.login(USER, PASS)
        s.send_message(msg)
    check("SMTP submission 587 with auth", True)
except Exception as e:
    check("SMTP submission 587 with auth", False, repr(e))

# 6. inbound SMTP on port 25 (unauthenticated delivery to local domain). The
# sender is forged, so whitelist it via the domain policy API (rspamd would
# otherwise reject it correctly: SPF/DMARC fail from an unknown host).
r = api_add("domain-policy", {"domain": DOMAIN, "object_list": "wl", "object_from": "*@debian.org"})
check("add sender whitelist (domain policy)", "success" in r or "exists" in r, r[:120])
token2 = uuid.uuid4().hex
msg2 = EmailMessage()
msg2["From"], msg2["To"], msg2["Subject"] = "lucy.sender@debian.org", USER, f"lucy inbound test {token2}"
msg2["Date"] = email.utils.formatdate()
msg2["Message-ID"] = email.utils.make_msgid(domain="debian.org")
msg2.set_content(f"inbound {token2}\n")
# rspamd re-reads mailcow's settings map only every few minutes, so retry
# until the whitelist is active (or 15 minutes pass).
deadline, last = time.time() + 900, None
while True:
    try:
        with smtplib.SMTP(HOST, 25, timeout=60) as s:
            s.ehlo("client.example.org")
            s.starttls(context=ctx)
            s.ehlo("client.example.org")
            s.send_message(msg2)
        last = None
        break
    except smtplib.SMTPDataError as e:
        last = e
        if time.time() > deadline:
            break
        time.sleep(20)
    except Exception as e:
        last = e
        break
check("inbound SMTP 25", last is None, repr(last) if last else "")

# 7. IMAP retrieval
def imap_find(user, tok, timeout=120):
    deadline = time.time() + timeout
    last = ""
    while time.time() < deadline:
        try:
            m = imaplib.IMAP4_SSL(HOST, 993, ssl_context=ctx)
            m.login(user, PASS)
            m.select("INBOX")
            typ, data = m.search(None, "SUBJECT", tok)
            ids = data[0].split()
            if ids:
                typ, msgdata = m.fetch(ids[-1], "(RFC822)")
                raw = msgdata[0][1].decode("utf-8", "replace")
                m.logout()
                return raw
            m.logout()
        except Exception as e:
            last = repr(e)
        time.sleep(3)
    return last or None


raw = imap_find(USER2, token)
check("IMAP: submitted mail delivered", bool(raw) and token in raw)
if raw and token in raw:
    check("rspamd processed mail (DKIM signed by rspamd)", "DKIM-Signature:" in raw and "d=lucy.test" in raw)
raw2 = imap_find(USER, token2)
check("IMAP: inbound mail delivered", bool(raw2) and token2 in raw2, "" if raw2 and token2 in raw2 else str(raw2)[:200])

# 8. SOGo
st, html = get("/SOGo/")
check("SOGo web UI", st == 200 and "SOGo" in html)

failed = [n for n, ok in results if not ok]
print(f"\n{len(results) - len(failed)}/{len(results)} checks passed")
sys.exit(1 if failed else 0)
