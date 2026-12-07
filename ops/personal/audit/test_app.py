import unittest
import uuid
from unittest.mock import patch

import httpx

from app import app


class AuditIngressTests(unittest.IsolatedAsyncioTestCase):
    async def test_authentication_is_per_service_and_health_does_not_write_events(self):
        wanted = "a" * 64
        app.state.tokens = {
            "whatsapp": f"Bearer {wanted}".encode(),
            "telegram": f"Bearer {'b' * 64}".encode(),
        }
        claim = {
            "service": "whatsapp", "operation": "tools/call", "tool": "list_messages",
            "client": "c" * 64, "grant": str(uuid.uuid4()), "correlation": str(uuid.uuid4()),
            "outcome": "allowed", "reason": "ok",
        }
        async with httpx.AsyncClient(base_url="http://127.0.0.1:18788", transport=httpx.ASGITransport(app=app)) as client:
            with patch("app.record") as recorder:
                headers = {"Authorization": f"Bearer {wanted}"}
                self.assertEqual((await client.get("/audit/whatsapp/health", headers=headers)).status_code, 204)
                self.assertEqual((await client.post("/audit/telegram", headers=headers, json=claim)).status_code, 401)
                self.assertEqual((await client.post("/audit/whatsapp", json=claim)).status_code, 401)
                self.assertEqual((await client.post("/audit/whatsapp", headers=headers, content=b"x" * 2049)).status_code, 413)
                self.assertEqual((await client.post("/audit/whatsapp", headers=headers, json={"service":"telegram"})).status_code, 400)
                recorder.assert_not_called()
                self.assertEqual((await client.post("/audit/whatsapp", headers=headers, json=claim)).status_code, 204)
                recorder.assert_called_once_with(claim)
