#!/usr/bin/env python3
"""Chat with a running orchestrator from the terminal, until there is a frontend.

Signs in to Supabase with an email and a password, which is asked for and not
stored. Needs SUPABASE_URL and SUPABASE_PUBLISHABLE_KEY in .env.
Usage, from the project folder: python3 dev/chat.py you@example.com
"""
import getpass
import json
import os
import sys
import urllib.error
import urllib.request


def post(url, body, headers):
    req = urllib.request.Request(url, json.dumps(body).encode(), {"Content-Type": "application/json", **headers})
    try:
        with urllib.request.urlopen(req, timeout=310) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        return {"failed": f"HTTP {e.code}: {e.read().decode(errors='replace')}"}
    except urllib.error.URLError as e:
        return {"failed": f"{url}: {e.reason}"}


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    env = {}
    with open(".env") as f:
        for line in f:
            name, sep, value = line.strip().partition("=")
            if sep and not name.startswith("#"):
                env[name] = value.strip("\"'")
    api = os.environ.get("ORCHESTRATOR_URL", "http://127.0.0.1:8080")
    login = post(env["SUPABASE_URL"] + "/auth/v1/token?grant_type=password",
                 {"email": sys.argv[1], "password": getpass.getpass("Supabase password: ")},
                 {"apikey": env["SUPABASE_PUBLISHABLE_KEY"]})
    if "failed" in login:
        sys.exit("sign-in failed: " + login["failed"])
    conversation = ""
    print("Ask a question; Ctrl-D ends.")
    while True:
        try:
            question = input("\n> ").strip()
        except EOFError:
            return
        if not question:
            continue
        res = post(api + "/v1/chat", {"message": question, "conversation_id": conversation},
                   {"Authorization": "Bearer " + login["access_token"]})
        if "failed" in res:
            print(res["failed"])
            continue
        conversation = res["conversation_id"]
        for s in res["steps"]:
            print(f"  [{s['route']}: {s['tool']}{' failed' if s['failed'] else ''}]")
        print(res["answer"])


if __name__ == "__main__":
    main()
