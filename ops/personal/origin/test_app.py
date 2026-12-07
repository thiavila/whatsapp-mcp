import unittest

import httpx

from app import app, MAX_REQUEST_BYTES


class OriginTests(unittest.IsolatedAsyncioTestCase):
    async def test_only_authenticated_requests_reach_the_fixed_socket_target(self):
        calls = []

        def upstream(request):
            calls.append(request)
            return httpx.Response(200, json={"result": "synthetic"})

        token = "a" * 64
        app.state.expected_authorization = ("Bearer " + token).encode("ascii")
        upstream_client = httpx.AsyncClient(
            base_url="http://127.0.0.1:8782",
            transport=httpx.MockTransport(upstream),
        )
        app.state.upstream = upstream_client
        async with upstream_client, httpx.AsyncClient(
            base_url="http://127.0.0.1:18782", transport=httpx.ASGITransport(app=app)
        ) as client:
            self.assertEqual((await client.post("/mcp", content=b"{}")).status_code, 401)
            self.assertEqual((await client.post("/mcp", headers=[
                ("Authorization", "Bearer " + token), ("Authorization", "Bearer " + token)
            ])).status_code, 401)
            headers = {
                "Authorization": "Bearer " + token,
                "Origin": "https://caller.example.test",
                "MCP-Protocol-Version": "2025-11-25",
            }
            self.assertEqual((await client.post(
                "/mcp", headers=headers, content=b"a" * (MAX_REQUEST_BYTES + 1)
            )).status_code, 413)
            self.assertEqual(calls, [])
            accepted = await client.post("/mcp", headers=headers, content=b"{}")
            self.assertEqual(accepted.json(), {"result": "synthetic"})
            self.assertEqual(len(calls), 1)
            self.assertEqual(str(calls[0].url), "http://127.0.0.1:8782/mcp")
            self.assertNotIn("Authorization", calls[0].headers)
            self.assertNotIn("Origin", calls[0].headers)
            self.assertEqual(calls[0].headers["MCP-Protocol-Version"], "2025-11-25")
