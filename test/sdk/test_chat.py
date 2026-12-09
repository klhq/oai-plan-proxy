"""openai-python reads /v1/chat/completions answers from the proxy."""

import json

import openai
import pytest
from openai.types.chat import ChatCompletion, ChatCompletionChunk
from pydantic import BaseModel

from conftest import strict

MESSAGES = [{"role": "user", "content": "What is the weather?"}]

TOOLS = [
    {
        "type": "function",
        "function": {
            "name": "get_weather",
            "description": "Look up the weather in a city.",
            "parameters": {
                "type": "object",
                "properties": {"city": {"type": "string"}},
                "required": ["city"],
            },
        },
    }
]


class Weather(BaseModel):
    city: str
    temperature_c: int


def collect(stream):
    """Read a chunk stream into its text, tool calls by index, finish
    reason, and the chunks themselves, each validated."""
    chunks = [strict(c) for c in stream]
    text, calls, finish = "", {}, None
    for c in chunks:
        assert isinstance(c, ChatCompletionChunk)
        for choice in c.choices:
            text += choice.delta.content or ""
            for tc in choice.delta.tool_calls or []:
                call = calls.setdefault(tc.index, {"id": None, "name": "", "arguments": ""})
                call["id"] = call["id"] or tc.id
                call["name"] += tc.function.name or "" if tc.function else ""
                call["arguments"] += tc.function.arguments or "" if tc.function else ""
            finish = choice.finish_reason or finish
    first = next(c for c in chunks if c.choices)
    assert first.choices[0].delta.role == "assistant"
    return text, calls, finish, chunks


def create(client, model, stream, **kw):
    """Ask once and return text, tool calls by index and finish reason, the
    same way for either mode."""
    if stream:
        text, calls, finish, _ = collect(
            client.chat.completions.create(model=model, messages=MESSAGES, stream=True, **kw)
        )
        return text, calls, finish
    c = strict(client.chat.completions.create(model=model, messages=MESSAGES, **kw))
    assert isinstance(c, ChatCompletion)
    assert len(c.choices) == 1
    msg = c.choices[0].message
    calls = {
        i: {"id": tc.id, "name": tc.function.name, "arguments": tc.function.arguments}
        for i, tc in enumerate(msg.tool_calls or [])
    }
    return msg.content or "", calls, c.choices[0].finish_reason


@pytest.mark.parametrize("stream", [False, True])
def test_plain_text(client, stream):
    text, calls, finish = create(client, "text", stream)
    assert text == "Hello from the fake upstream."
    assert calls == {}
    assert finish == "stop"


@pytest.mark.parametrize("stream", [False, True])
def test_one_tool_call(client, stream):
    text, calls, finish = create(client, "tool", stream, tools=TOOLS)
    assert text == ""
    assert finish == "tool_calls"
    assert list(calls) == [0]
    assert calls[0]["id"] == "call_1"
    assert calls[0]["name"] == "get_weather"
    assert json.loads(calls[0]["arguments"]) == {"city": "Paris"}


@pytest.mark.parametrize("stream", [False, True])
def test_parallel_tool_calls_with_arguments_only_in_the_finished_call(client, stream):
    _, calls, finish = create(client, "parallel-tools", stream, tools=TOOLS)
    assert finish == "tool_calls"
    assert sorted(calls) == [0, 1]
    assert [calls[i]["id"] for i in (0, 1)] == ["call_1", "call_2"]
    assert [json.loads(calls[i]["arguments"]) for i in (0, 1)] == [{"city": "Paris"}, {"city": "Tokyo"}]


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("with_tool", [False, True])
@pytest.mark.parametrize(
    "reason,finish", [("content_filter", "content_filter"), ("max_output_tokens", "length")]
)
def test_a_response_cut_short_says_why(client, stream, with_tool, reason, finish):
    model = f"incomplete-{reason}" + ("-tool" if with_tool else "")
    kw = {"tools": TOOLS} if with_tool else {}
    text, calls, got = create(client, model, stream, **kw)
    # Never tool_calls: the truncated arguments must not be run.
    assert got == finish
    if with_tool:
        assert calls[0]["arguments"] == '{"city":"Pa'
    else:
        assert text == "Hello fr"


@pytest.mark.parametrize(
    "reason,error",
    [
        ("content_filter", openai.ContentFilterFinishReasonError),
        ("max_output_tokens", openai.LengthFinishReasonError),
    ],
)
def test_parse_refuses_a_structured_answer_cut_short(client, reason, error):
    with pytest.raises(error):
        client.chat.completions.parse(model=f"incomplete-{reason}", messages=MESSAGES, response_format=Weather)


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("model", ["usage-limit-http", "usage-limit-event"])
def test_the_usage_limit_is_a_rate_limit_error_the_sdk_does_not_retry(counted, model, stream):
    with pytest.raises(openai.RateLimitError) as e:
        create(counted.client, model, stream)
    assert e.value.status_code == 429
    assert e.value.code == "subscription_sharing_usage_limit_exceeded"
    assert e.value.response.headers["x-should-retry"] == "false"
    if model == "usage-limit-http":
        assert int(e.value.response.headers["retry-after"]) > 0
    assert len(counted.requests) == 1


def test_a_stream_that_fails_after_output_raises(client):
    got = ""
    with pytest.raises(openai.APIError) as e:
        for chunk in client.chat.completions.create(model="fail-after-output", messages=MESSAGES, stream=True):
            for choice in chunk.choices:
                got += choice.delta.content or ""
    assert got == "Hello fr"
    assert e.value.code == "server_error"


def test_a_failure_after_output_is_an_error_without_streaming(client):
    with pytest.raises(openai.InternalServerError) as e:
        client.chat.completions.create(model="fail-after-output", messages=MESSAGES)
    assert e.value.status_code == 502


@pytest.mark.parametrize("stream", [False, True])
def test_a_quiet_upstream_is_a_504(client, stream):
    with pytest.raises(openai.InternalServerError) as e:
        create(client, "quiet", stream)
    assert e.value.status_code == 504
    assert e.value.code == "upstream_timeout"


def test_a_stream_that_goes_quiet_after_output_raises(client):
    got = ""
    with pytest.raises(openai.APIError) as e:
        for chunk in client.chat.completions.create(model="quiet-after-output", messages=MESSAGES, stream=True):
            for choice in chunk.choices:
                got += choice.delta.content or ""
    assert got == "Hello fr"
    assert e.value.code == "upstream_timeout"


def test_stream_helper_assembles_text(client):
    with client.chat.completions.stream(model="text", messages=MESSAGES) as s:
        done = [e.content for e in s if e.type == "content.done"]
        final = s.get_final_completion()
    assert done == ["Hello from the fake upstream."]
    assert final.choices[0].message.role == "assistant"
    assert final.choices[0].message.content == "Hello from the fake upstream."
    assert final.choices[0].finish_reason == "stop"


@pytest.mark.parametrize("model", ["tool", "parallel-tools"])
def test_stream_helper_assembles_tool_calls(client, model):
    with client.chat.completions.stream(model=model, messages=MESSAGES, tools=TOOLS) as s:
        done = [(e.name, json.loads(e.arguments)) for e in s if e.type == "tool_calls.function.arguments.done"]
        final = s.get_final_completion()
    want = [("get_weather", {"city": "Paris"})]
    if model == "parallel-tools":
        want.append(("get_weather", {"city": "Tokyo"}))
    assert done == want
    assert final.choices[0].message.role == "assistant"
    calls = final.choices[0].message.tool_calls
    assert [(c.function.name, json.loads(c.function.arguments)) for c in calls] == want
    assert final.choices[0].finish_reason == "tool_calls"


def test_include_usage_adds_a_final_usage_chunk(client):
    _, _, _, chunks = collect(
        client.chat.completions.create(
            model="text", messages=MESSAGES, stream=True, stream_options={"include_usage": True}
        )
    )
    last = chunks[-1]
    assert last.choices == []
    assert last.usage.prompt_tokens == 12
    assert last.usage.completion_tokens == 7
    assert last.usage.total_tokens == 19
    assert last.usage.prompt_tokens_details.cached_tokens == 4
    assert all(c.usage is None for c in chunks[:-1])


def test_without_include_usage_no_chunk_carries_usage(client):
    _, _, _, chunks = collect(client.chat.completions.create(model="text", messages=MESSAGES, stream=True))
    assert all(c.usage is None for c in chunks)
    assert all(c.choices for c in chunks)


def test_usage_without_streaming(client):
    c = client.chat.completions.create(model="text", messages=MESSAGES)
    assert (c.usage.prompt_tokens, c.usage.completion_tokens, c.usage.total_tokens) == (12, 7, 19)


def test_stream_helper_reports_usage_when_asked(client):
    with client.chat.completions.stream(
        model="text", messages=MESSAGES, stream_options={"include_usage": True}
    ) as s:
        final = s.get_final_completion()
    assert final.usage.total_tokens == 19


def test_structured_output_parses(client):
    c = client.chat.completions.parse(model="structured", messages=MESSAGES, response_format=Weather)
    assert c.choices[0].message.parsed == Weather(city="Paris", temperature_c=18)


def test_structured_output_parses_from_the_stream_helper(client):
    with client.chat.completions.stream(model="structured", messages=MESSAGES, response_format=Weather) as s:
        final = s.get_final_completion()
    assert final.choices[0].message.parsed == Weather(city="Paris", temperature_c=18)
