import http.server, os, json, socket
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/health":
            body = b"ok"
        else:
            data = {
                "greeting": os.environ.get("GREETING"),
                "from_env_file": os.environ.get("FROM_ENV_FILE"),
                "secret": open("/run/secrets/api_key").read().strip(),
                "config": open("/etc/app/app.conf").read().strip(),
                "seeded": open("/seed/seed.txt").read().strip(),
                "uid": os.getuid(),
                "db_resolves": socket.gethostbyname("cache"),
            }
            body = json.dumps(data).encode()
        self.send_response(200); self.end_headers(); self.wfile.write(body)
http.server.HTTPServer(("0.0.0.0", 8000), H).serve_forever()
