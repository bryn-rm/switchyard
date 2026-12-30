"""Exercise the built gateway on loopback with the official OpenAI client."""

import json
import os
from pathlib import Path
import queue
import subprocess
import threading
import time
import unittest

import httpx
import openai


API_KEY = "test-only-key-" + "0" * 32


def tool(name, **options):
    return {"type": "function", "function": {"name": name, "parameters": {"type": "object", "properties": {}}, **options}}


class GatewayTest(unittest.TestCase):
    """Runs one gateway for the tests of a subclass."""

    settings = {}

    @classmethod
    def setUpClass(cls):
        binary = Path(__file__).resolve().parents[2] / "bin" / "gateway"
        cls.server = subprocess.Popen(
            [binary],
            # Settings and keys from the developer's shell must not reach it.
            env={**{k: v for k, v in os.environ.items() if not k.startswith("SWITCHYARD_")}, "SWITCHYARD_ADDR": "127.0.0.1:0", "SWITCHYARD_LOG_LEVEL": "info", "SWITCHYARD_API_KEY": API_KEY, **cls.settings},
            stderr=subprocess.PIPE,
            text=True,
        )
        cls.addClassCleanup(cls.stop_server)
        # Keep reading so that request logs cannot fill the pipe.
        cls.logs = queue.Queue()
        threading.Thread(target=cls.read_logs, daemon=True).start()
        cls.base_url = f"http://{cls.wait_for_log('gateway listening')['addr']}/v1"
        cls.client = openai.OpenAI(
            base_url=cls.base_url,
            api_key=API_KEY,
            max_retries=0,
            timeout=20,  # The gateway retries before it reports a failure.
            http_client=httpx.Client(trust_env=False),
        )
        cls.addClassCleanup(cls.client.close)

    @classmethod
    def read_logs(cls):
        for line in cls.server.stderr:
            cls.logs.put(json.loads(line))

    @classmethod
    def wait_for_log(cls, message, **fields):
        deadline = time.monotonic() + 5
        while True:
            line = cls.logs.get(timeout=max(0, deadline - time.monotonic()))
            if line["msg"] == message and fields.items() <= line.items():
                return line

    @classmethod
    def stop_server(cls):
        cls.server.terminate()
        try:
            cls.server.wait(timeout=5)
        except subprocess.TimeoutExpired:
            cls.server.kill()
            cls.server.wait()
            raise


class ChatCompatibility(GatewayTest):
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
        attempt = self.wait_for_log("attempt completed", request_id=short._request_id)
        self.assertEqual(attempt["model"], "mock/chat")
        self.wait_for_log("request", request_id=short._request_id, status=200)

    def test_history(self):
        create = self.client.chat.completions.create
        user = {"role": "user", "content": "hello"}
        reply = create(model="mock/chat", messages=[user]).choices[0].message
        for previous in [reply, reply.model_dump(), reply.model_dump(exclude_none=True)]:
            with self.subTest(previous=previous):
                result = create(model="mock/chat", messages=[user, previous, user])
                self.assertEqual(result.usage.prompt_tokens, 4)

    def test_streaming(self):
        messages = [{"role": "user", "content": "two words"}]
        with self.client.chat.completions.create(
            model="switchyard/auto", messages=messages, stream=True, stream_options={"include_usage": True}
        ) as stream:
            chunks = list(stream)
        *answer, usage = chunks
        self.assertEqual({chunk.model for chunk in chunks}, {"mock/chat"})
        self.assertEqual(len({chunk.id for chunk in chunks}), 1)
        self.assertEqual(answer[0].choices[0].delta.role, "assistant")
        self.assertEqual([c.choices[0].delta.content for c in answer], ["", "Mock ", "response", None])
        self.assertEqual([c.choices[0].finish_reason for c in answer], [None, None, None, "stop"])
        self.assertEqual(usage.choices, [])
        self.assertEqual(usage.usage.total_tokens, 4)
        request_id = usage.id.removeprefix("chatcmpl-")
        self.wait_for_log("attempt completed", request_id=request_id, stream=True)
        self.wait_for_log("request", request_id=request_id, status=200)

    def test_interrupted_stream(self):
        stream = self.client.chat.completions.create(
            model="mock/interrupted", messages=[{"role": "user", "content": "hello"}], stream=True
        )
        received = []
        with self.assertRaises(openai.APIError) as caught:
            for chunk in stream:
                received.append(chunk.choices[0].delta.content)
        self.assertEqual(received, ["", "Mock "])
        self.assertEqual(caught.exception.code, "provider_unavailable")

    def test_tools(self):
        completions = self.client.chat.completions
        options = {"model": "mock/chat", "tools": [tool("first"), tool("second")]}

        def unary(messages):
            return completions.create(messages=messages, **options).choices[0]

        def streamed(messages):
            with completions.stream(messages=messages, **options) as stream:
                return stream.get_final_completion().choices[0]

        for ask in [unary, streamed]:
            with self.subTest(ask=ask.__name__):
                messages = [{"role": "user", "content": "hello"}]
                choice = ask(messages)
                self.assertEqual(choice.finish_reason, "tool_calls")
                self.assertIsNone(choice.message.content)
                calls = choice.message.tool_calls
                self.assertEqual([call.function.name for call in calls], ["first", "second"])
                self.assertEqual(len({call.id for call in calls}), 2)
                for previous in [choice.message, choice.message.model_dump(), choice.message.model_dump(exclude_none=True)]:
                    results = []
                    for call in calls:
                        self.assertEqual(json.loads(call.function.arguments), {"mock": "argument"})
                        results.append({"role": "tool", "tool_call_id": call.id, "content": "done"})
                    answer = ask([*messages, previous, *results])
                    self.assertEqual(answer.finish_reason, "stop")
                    self.assertEqual(answer.message.content, "Mock response")

        named = completions.create(
            messages=[{"role": "user", "content": "hello"}], parallel_tool_calls=False,
            tool_choice={"type": "function", "function": {"name": "second"}}, **options
        )
        self.assertEqual([c.function.name for c in named.choices[0].message.tool_calls], ["second"])

    def test_models(self):
        models = {model.id: model.owned_by for model in self.client.models.list()}
        self.assertEqual(models["mock/chat"], "mock")
        self.assertEqual(models["switchyard/auto"], "mock")

    def test_authentication(self):
        with self.assertRaises(openai.AuthenticationError) as caught:
            self.client.with_options(api_key="wrong").models.list()
        self.assertEqual(caught.exception.code, "invalid_api_key")

    def test_errors(self):
        for model, options, exception, code in [
            ("unknown", {}, openai.NotFoundError, "model_not_found"),
            ("mock/chat", {"temperature": -1}, openai.BadRequestError, "invalid_request"),
            ("mock/chat", {"max_tokens": 1025}, openai.BadRequestError, "invalid_request"),
            ("mock/chat", {"n": 2}, openai.BadRequestError, "unsupported_feature"),
            ("mock/chat", {"tools": [tool("f", strict=True)]}, openai.BadRequestError, "unsupported_feature"),
            ("mock/chat", {"tool_choice": "required"}, openai.BadRequestError, "invalid_request"),
            ("mock/rate-limit", {"stream": True}, openai.RateLimitError, "rate_limit_exceeded"),
            ("mock/error", {}, openai.InternalServerError, "provider_unavailable"),
            ("mock/timeout", {}, openai.InternalServerError, "timeout"),
            ("mock/malformed", {}, openai.InternalServerError, "upstream_error"),
            ("mock/rejected", {}, openai.BadRequestError, "provider_rejected_request"),
            ("mock/rate-limit", {}, openai.RateLimitError, "rate_limit_exceeded"),
        ]:
            with self.subTest(model=model, options=options):
                with self.assertRaises(exception) as caught:
                    self.client.chat.completions.create(
                        model=model, messages=[{"role": "user", "content": "hello"}], **options
                    )
                self.assertEqual(caught.exception.code, code)
                self.assertTrue(caught.exception.request_id)
                if model == "mock/rate-limit":
                    self.assertEqual(caught.exception.response.headers["retry-after"], "2")


class Resilience(GatewayTest):
    settings = {"SWITCHYARD_FALLBACKS": "resilient=mock/error,mock/chat;broken=mock/interrupted,mock/chat", "SWITCHYARD_MAX_ATTEMPTS": "2"}
    messages = [{"role": "user", "content": "hello"}]

    def test_fallback(self):
        create = self.client.chat.completions.create
        result = create(model="resilient", messages=self.messages)
        self.assertEqual(result.model, "mock/chat")
        failed = self.wait_for_log("attempt failed", request_id=result._request_id)
        answered = self.wait_for_log("attempt completed", request_id=result._request_id)
        self.assertEqual((failed["model"], failed["attempt"], failed["trigger"]), ("mock/error", 1, "initial"))
        self.assertEqual((answered["model"], answered["attempt"], answered["trigger"]), ("mock/chat", 2, "fallback"))
        self.assertNotEqual(failed["attempt_id"], answered["attempt_id"])

        chunks = list(create(model="resilient", messages=self.messages, stream=True))
        self.assertEqual({chunk.model for chunk in chunks}, {"mock/chat"})
        self.assertEqual(chunks[-1].choices[0].finish_reason, "stop")

    def test_no_fallback_after_output(self):
        received = []
        with self.assertRaises(openai.APIError) as caught:
            for chunk in self.client.chat.completions.create(model="broken", messages=self.messages, stream=True):
                received.append((chunk.model, chunk.choices[0].delta.content))
        self.assertEqual(received, [("mock/interrupted", ""), ("mock/interrupted", "Mock ")])
        self.assertEqual(caught.exception.code, "provider_unavailable")


class RejectedKey(GatewayTest):
    def test_provider_is_paused(self):
        """A rejected key affects every model of its provider."""
        for model in ["mock/unauthorized", "mock/chat"]:
            with self.assertRaises(openai.InternalServerError) as caught:
                self.client.chat.completions.create(model=model, messages=[{"role": "user", "content": "hello"}])
            self.assertEqual(caught.exception.code, "upstream_error")
        self.assertGreater(int(caught.exception.response.headers["retry-after"]), 20)
        self.wait_for_log("provider paused", provider="mock", error_kind="authentication")


if __name__ == "__main__":
    unittest.main()
