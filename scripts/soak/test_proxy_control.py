#!/usr/bin/env python3
# input: real soak proxy control handler and conditional-switch HTTP requests
# output: checks compare-and-switch and advertised capability without starting Docker
# pos: regression for atomic fault-routing ownership
# note: if this file changes, update this header and scripts/soak/README.md.
import json
from http.server import HTTPServer
from pathlib import Path
import threading
import unittest
from urllib.error import HTTPError
from urllib.request import urlopen


class ProxyControlTest(unittest.TestCase):
    def test_conditional_switch_rejects_changed_route(self):
        source = (Path(__file__).parents[2] / "deploy" / "soak" / "proxy.py").read_text()
        namespace = {}
        exec(compile(source[:source.index("for n in LINKS:")], "proxy.py", "exec"), namespace)
        server = HTTPServer(("127.0.0.1", 0), namespace["Ctrl"])
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        url = f"http://127.0.0.1:{server.server_port}"
        try:
            with urlopen(url + "/capabilities", timeout=2) as response:
                capabilities = json.load(response)
                self.assertTrue(capabilities["conditional_switch"])
                self.assertTrue(capabilities["conditional_switch_owner"])
            with urlopen(url + "/point?name=minio&to=gone&if=minio", timeout=2) as response:
                self.assertEqual(response.status, 200)
            with self.assertRaises(HTTPError) as error:
                urlopen(url + "/point?name=minio&to=minio&if=http503", timeout=2)
            self.assertEqual(error.exception.code, 409)
            with urlopen(url + "/status", timeout=2) as response:
                self.assertEqual(json.load(response)["minio"]["to"], "gone")
            with urlopen(url + "/point?name=minio&to=minio&if=gone", timeout=2):
                pass
            token = "a" * 32
            with urlopen(url + f"/point?name=minio&to=http503&if=minio&owner={token}", timeout=2):
                pass
            with urlopen(url + "/point?name=minio&to=http503", timeout=2):
                pass
            with self.assertRaises(HTTPError) as error:
                urlopen(url + f"/point?name=minio&to=minio&if=http503&if_owner={token}", timeout=2)
            self.assertEqual(error.exception.code, 409)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()


if __name__ == "__main__":
    unittest.main()
