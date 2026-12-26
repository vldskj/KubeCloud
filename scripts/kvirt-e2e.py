#!/usr/bin/env python3
"""Runs a command that tests the kvirt cluster (http://192.168.140.99) logged in as an account of its own:

  (cd frontend && ../scripts/kvirt-e2e.py npx playwright test volumes)
  (cd backend && KUBECONFIG=... ../scripts/kvirt-e2e.py go test -tags e2e ./e2e/ -run TestAccounts -v)

The account is the admin "e2e-admin". Its random password is only in the cluster, in the Secret fjord-e2e-admin, and
reaches the command as FJORD_E2E_PASSWORD; it is never printed. The first run makes both, logged in with the Secret
fjord-bootstrap-admin. When the password does not work any more, delete the Secret fjord-e2e-admin and run this again.

FJORD_KUBECTL is the kubectl command that reaches the cluster (default: kubectl), FJORD_UI_URL another console.
"""
import base64
import http.cookiejar
import json
import os
import secrets
import shlex
import subprocess
import sys
import urllib.error
import urllib.request

USER = "e2e-admin"
UI = os.environ.get("FJORD_UI_URL", "http://192.168.140.99").rstrip("/")
API = os.environ.get("FJORD_E2E_API", UI + "/api/v1").rstrip("/")


def fail(message):
    sys.exit("kvirt-e2e.py: " + message)


def kubectl(*args, stdin=None):
    command = shlex.split(os.environ.get("FJORD_KUBECTL", "kubectl")) + ["-n", "fjord-system", *args]
    # Without an input of its own kubectl, over SSH, would take what is meant for the command that comes after.
    source = {"stdin": subprocess.DEVNULL} if stdin is None else {"input": stdin}
    result = subprocess.run(command, stdout=subprocess.PIPE, text=True, **source)
    if result.returncode != 0:
        fail(f"kubectl {args[0]} {args[1]} failed")
    return result.stdout


def password_in(secret):
    """The password in a Secret, or "" when there is no such Secret."""
    return base64.b64decode(kubectl("get", "secret", secret, "--ignore-not-found", "-o", "jsonpath={.data.password}")).decode()


class Session:
    def __init__(self):
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))

    def call(self, what, method, path, body=None, also=()):
        """Sends a request and returns the status and the data in the answer. Statuses not in also end the script."""
        request = urllib.request.Request(API + path, json.dumps(body or {}).encode(), {"Content-Type": "application/json"}, method=method)
        try:
            with self.opener.open(request, timeout=60) as response:
                raw = response.read()
                return response.status, json.loads(raw)["data"] if raw else None
        except urllib.error.HTTPError as e:
            if e.code in also:
                return e.code, json.loads(e.read())["error"]["code"]
            fail(f"{what}: {e.code}")
        except OSError as e:
            fail(f"{what}: {e}")

    def login(self, user, password):
        self.call(f"log in as {user} at {API}", "POST", "/auth/login", {"id": user, "password": password})

    def logout(self):
        self.call("log out", "POST", "/auth/logout")


def make_account():
    bootstrap = password_in("fjord-bootstrap-admin")
    if not bootstrap:
        fail(f"there is no Secret fjord-bootstrap-admin to make {USER} with")
    admin = Session()
    admin.login("admin", bootstrap)
    status, made = admin.call(f"make {USER}", "POST", "/admin/users", {"id": USER, "displayName": "e2e", "role": "admin"}, also=[409])
    if made == "USER_ID_RETIRED":
        fail(f"the user {USER} was deleted, and the ID of a deleted user is not given out again")
    if status == 409:
        admin.call(f"enable {USER}", "PATCH", f"/admin/users/{USER}", {"role": "admin", "disabled": False})
        _, made = admin.call(f"reset the password of {USER}", "POST", f"/admin/users/{USER}/reset-password")
    password = secrets.token_hex(24)
    account = Session()
    account.login(USER, made["temporaryPassword"])
    account.call(f"set the password of {USER}", "PUT", "/auth/password", {"current": made["temporaryPassword"], "new": password})
    kubectl("create", "secret", "generic", "fjord-e2e-admin", "--from-file=password=/dev/stdin", stdin=password)
    account.logout()
    admin.logout()
    return password


def main():
    if len(sys.argv) < 2:
        sys.exit(__doc__)
    password = password_in("fjord-e2e-admin") or make_account()
    check = Session()
    check.login(USER, password)
    check.logout()
    os.environ.update(FJORD_UI_URL=UI, FJORD_E2E_API=API, FJORD_E2E_USER=USER, FJORD_E2E_PASSWORD=password)
    try:
        os.execvp(sys.argv[1], sys.argv[1:])
    except OSError as e:
        fail(f"{sys.argv[1]}: {e}")


main()
