"""Exercise the built gateway on loopback with the official OpenAI client."""

import json
import os
from pathlib import Path
import selectors
import subprocess
import unittest

import httpx
import openai


class ChatCompatibility(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        binary = Path(__file__).resolve().parents[2] / "bin" / "gateway"
        cls.server = subprocess.Popen(
            [binary],
            env={**os.environ, "SWITCHYARD_ADDR": "127.0.0.1:0", "SWITCHYARD_LOG_LEVEL": "info"},
            stderr=subprocess.PIPE,
            text=True,
        )
        cls.addClassCleanup(cls.stop_server)
        with selectors.DefaultSelector() as selector:
            selector.register(cls.server.stderr, selectors.EVENT_READ)
            if not selector.select(timeout=5):
                raise RuntimeError("gateway startup timed out")
        address = json.loads(cls.server.stderr.readline())["addr"]
        cls.client = openai.OpenAI(
            base_url=f"http://{address}/v1",
            api_key="unused",
            max_retries=0,
            timeout=5,
            http_client=httpx.Client(trust_env=False),
        )
        cls.addClassCleanup(cls.client.close)

    @classmethod
    def stop_server(cls):
        cls.server.terminate()
        try:
            cls.server.wait(timeout=5)
        except subprocess.TimeoutExpired:
            cls.server.kill()
            cls.server.wait()
            raise
        finally:
            cls.server.stderr.close()

    def test_completion(self):
        create = self.client.chat.completions.create
        messages = [{"role": "user", "content": "two words"}]
        result = create(model="switchyard/auto", messages=messages, temperature=0)
        self.assertEqual(result.model, "mock/chat")
        self.assertEqual(result.object, "chat.completion")
        self.assertGreater(result.created, 0)
        self.assertTrue(result._request_id)
        self.assertEqual(result.id, "chatcmpl-" + result._request_id)
        choice, = result.choices
        self.assertEqual(choice.index, 0)
        self.assertEqual(choice.message.role, "assistant")
        self.assertEqual(choice.message.content, "Mock response")
        self.assertEqual(choice.finish_reason, "stop")
        self.assertEqual(result.usage.prompt_tokens, 2)
        self.assertEqual(result.usage.completion_tokens, 2)
        self.assertEqual(result.usage.total_tokens, 4)

        short = create(model="mock/chat", messages=messages, max_tokens=1)
        self.assertEqual(short.choices[0].finish_reason, "length")
        self.assertEqual(short.choices[0].message.content, "Mock")
        self.assertNotEqual(short._request_id, result._request_id)

    def test_errors(self):
        for model, options, exception, code in [
            ("unknown", {}, openai.NotFoundError, "model_not_found"),
            ("mock/chat", {"temperature": -1}, openai.BadRequestError, "invalid_request"),
            ("mock/chat", {"max_tokens": 1025}, openai.BadRequestError, "invalid_request"),
            ("mock/chat", {"stream": True}, openai.BadRequestError, "unsupported_feature"),
            ("mock/error", {}, openai.InternalServerError, "provider_unavailable"),
        ]:
            with self.subTest(model=model, options=options):
                with self.assertRaises(exception) as caught:
                    self.client.chat.completions.create(
                        model=model, messages=[{"role": "user", "content": "hello"}], **options
                    )
                self.assertEqual(caught.exception.code, code)
                self.assertTrue(caught.exception.request_id)


if __name__ == "__main__":
    unittest.main()
