"""The service, as far as ovks-node sees it: gives the VM its configuration and prints the reports."""
import json
import ssl
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/node/v1/bootstrap":
            with open(sys.argv[1], "rb") as f:
                self.answer(200, f.read())
        elif self.path == "/node/v1/snapshot":
            with open("/run/seed/snapshot.db", "rb") as f:
                self.answer(200, f.read())
        else:
            print("report:", body["state"], body["step"], body.get("message", "")[-1500:], flush=True)
            self.answer(204)

    def answer(self, status, body=b""):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


server = HTTPServer(("127.0.0.1", 8443), Handler)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain("/run/seed/tls.crt", "/run/seed/tls.key")
server.socket = context.wrap_socket(server.socket, server_side=True)
server.serve_forever()
