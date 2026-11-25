import importlib.util
import json
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


MODULE_PATH = Path(__file__).resolve().parents[1] / "verify-runtime.py"
MODULE_SPEC = importlib.util.spec_from_file_location("verify_runtime", MODULE_PATH)
verify_runtime = importlib.util.module_from_spec(MODULE_SPEC)
MODULE_SPEC.loader.exec_module(verify_runtime)


VALID_CONFIG = """
worker_processes auto;
events { worker_connections 16; }
http {
    proxy_read_timeout 60s;
    proxy_send_timeout 60s;
}
"""


class VerifyRuntimeTests(unittest.TestCase):
    def test_valid_config_passes_static_checks(self):
        report = verify_runtime.verify_config(VALID_CONFIG)
        self.assertEqual(report.proxy_read_timeout_seconds, 60)
        self.assertEqual(report.proxy_send_timeout_seconds, 60)

    def test_worker_shutdown_timeout_is_forbidden(self):
        with self.assertRaises(verify_runtime.ConfigValidationError):
            verify_runtime.verify_config(VALID_CONFIG + "\nworker_shutdown_timeout 5s;\n")

    def test_inline_worker_shutdown_timeout_is_forbidden(self):
        config = VALID_CONFIG.replace(
            "http {", "http { worker_shutdown_timeout 5s;"
        )
        with self.assertRaises(verify_runtime.ConfigValidationError):
            verify_runtime.verify_config(config)

    def test_proxy_timeout_shorter_than_request_budget_is_rejected(self):
        config = VALID_CONFIG.replace("60s", "10s", 1)
        with self.assertRaises(verify_runtime.ConfigValidationError):
            verify_runtime.verify_config(config)

    def test_proxy_timeout_at_30_seconds_is_rejected(self):
        config = VALID_CONFIG.replace("60s", "30s", 1)
        with self.assertRaises(verify_runtime.ConfigValidationError):
            verify_runtime.verify_config(config)

    def test_shorter_override_in_dump_is_rejected_even_if_followed_by_valid_timeout(self):
        config = VALID_CONFIG.replace(
            "http {", "http { proxy_read_timeout 30s;"
        )
        with self.assertRaises(verify_runtime.ConfigValidationError):
            verify_runtime.verify_config(config)

    def test_native_nginx_dump_expands_include_for_validation(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = root / "nginx.conf"
            config.write_text("include /runtime/proxy.conf;\n", encoding="utf-8")
            binary = root / "nginx"
            binary.write_text(
                "#!/bin/sh\n"
                'test "$1" = "-T" || exit 1\n'
                "cat <<'CONFIG'\n"
                "# configuration file /runtime/nginx.conf:\n"
                "include /runtime/proxy.conf;\n"
                "# configuration file /runtime/proxy.conf:\n"
                + VALID_CONFIG
                + "CONFIG\n",
                encoding="utf-8",
            )
            binary.chmod(0o700)
            self.assertEqual(
                verify_runtime.main(["--config", str(config), "--nginx-binary", str(binary)]),
                0,
            )

    def test_unconfigured_503_response_is_parsed_as_json(self):
        response = verify_runtime.parse_unconfigured_response(
            503, '{"status":"unconfigured"}'
        )
        self.assertEqual(response, {"status": "unconfigured"})

    def test_malformed_probe_signal_does_not_become_zero(self):
        result = verify_runtime.ProbeResult.from_response(None, b"bad", 0.0125)
        self.assertIsNone(result.status)
        self.assertIsNone(result.json_body)
        self.assertGreater(result.elapsed_seconds, 0)

    def test_http_probe_records_status_body_and_timing(self):
        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                payload = b'{"status":"unconfigured"}'
                self.send_response(503)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def log_message(self, *_args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            result = verify_runtime.probe_http(
                f"http://127.0.0.1:{server.server_port}/api/ping"
            )
        finally:
            server.shutdown()
            thread.join()
            server.server_close()
        self.assertEqual(result.status, 503)
        self.assertEqual(result.body, '{"status":"unconfigured"}')
        self.assertEqual(result.json_body, {"status": "unconfigured"})
        self.assertGreater(result.elapsed_seconds, 0)


if __name__ == "__main__":
    unittest.main()
