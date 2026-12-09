"""openai-python reads /v1/responses answers from the proxy."""

import json

import openai
import pytest
from openai.types.responses import Response
from pydantic import BaseModel

from conftest import strict

TOOLS = [
    {
        "type": "function",
        "name": "get_weather",
        "description": "Look up the weather in a city.",
        "parameters": {
            "type": "object",
            "properties": {"city": {"type": "string"}},
            "required": ["city"],
        },
        "strict": False,
    }
]


class Weather(BaseModel):
    city: str
    temperature_c: int


def create(client, model, stream, **kw):
    """Ask once and return the final response object, the same way for
    either mode. A stream must end with its terminal event, and that event's
    response is the answer."""
    if not stream:
        r = strict(client.responses.create(model=model, input="What is the weather?", **kw))
        assert isinstance(r, Response)
        return r
    events = [strict(e) for e in client.responses.create(model=model, input="What is the weather?", stream=True, **kw)]
    terminal = [e for e in events if e.type in ("response.completed", "response.incomplete", "response.failed")]
    assert len(terminal) == 1 and terminal[0] is events[-1], [e.type for e in events]
    return events[-1].response


def calls(r):
    return [(o.call_id, o.name, json.loads(o.arguments)) for o in r.output if o.type == "function_call"]


@pytest.mark.parametrize("stream", [False, True])
def test_plain_text(client, stream):
    r = create(client, "text", stream)
    assert r.status == "completed"
    assert r.output_text == "Hello from the fake upstream."
    assert (r.usage.input_tokens, r.usage.output_tokens, r.usage.total_tokens) == (12, 7, 19)


def test_text_deltas_add_up_to_the_answer(client):
    deltas = [
        e.delta
        for e in client.responses.create(model="text", input="hi", stream=True)
        if e.type == "response.output_text.delta"
    ]
    assert "".join(deltas) == "Hello from the fake upstream."


@pytest.mark.parametrize("stream", [False, True])
def test_one_tool_call(client, stream):
    r = create(client, "tool", stream, tools=TOOLS)
    assert r.status == "completed"
    assert calls(r) == [("call_1", "get_weather", {"city": "Paris"})]


@pytest.mark.parametrize("stream", [False, True])
def test_parallel_tool_calls_with_arguments_only_in_the_finished_call(client, stream):
    r = create(client, "parallel-tools", stream, tools=TOOLS)
    assert calls(r) == [
        ("call_1", "get_weather", {"city": "Paris"}),
        ("call_2", "get_weather", {"city": "Tokyo"}),
    ]


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("with_tool", [False, True])
@pytest.mark.parametrize("reason", ["content_filter", "max_output_tokens"])
def test_a_response_cut_short_is_an_incomplete_response(client, stream, with_tool, reason):
    model = f"incomplete-{reason}" + ("-tool" if with_tool else "")
    kw = {"tools": TOOLS} if with_tool else {}
    r = create(client, model, stream, **kw)
    assert r.status == "incomplete"
    assert r.incomplete_details.reason == reason
    assert r.output[0].status == "incomplete"


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("model", ["usage-limit-http", "usage-limit-event"])
def test_the_usage_limit_is_a_rate_limit_error_the_sdk_does_not_retry(counted, model, stream):
    with pytest.raises(openai.RateLimitError) as e:
        create(counted.client, model, stream)
    assert e.value.status_code == 429
    assert e.value.code == "subscription_sharing_usage_limit_exceeded"
    assert e.value.response.headers["x-should-retry"] == "false"
    assert len(counted.requests) == 1


def test_a_stream_that_fails_after_output_ends_failed(client):
    r = create(client, "fail-after-output", True)
    assert r.status == "failed"
    assert r.error.code == "server_error"


def test_the_stream_helper_gives_no_final_answer_after_a_failure(client):
    with client.responses.stream(model="fail-after-output", input="hi") as s:
        with pytest.raises(RuntimeError):
            s.get_final_response()


def test_a_failure_after_output_is_an_error_without_streaming(client):
    with pytest.raises(openai.InternalServerError) as e:
        client.responses.create(model="fail-after-output", input="hi")
    assert e.value.status_code == 502
    assert e.value.code == "server_error"


@pytest.mark.parametrize("stream", [False, True])
def test_a_quiet_upstream_is_a_504(client, stream):
    with pytest.raises(openai.InternalServerError) as e:
        create(client, "quiet", stream)
    assert e.value.status_code == 504
    assert e.value.code == "upstream_timeout"


def test_the_stream_helper_gives_no_final_answer_after_upstream_goes_quiet(client):
    with client.responses.stream(model="quiet-after-output", input="hi") as s:
        with pytest.raises(RuntimeError):
            s.get_final_response()


@pytest.mark.parametrize("model", ["text", "tool", "parallel-tools"])
def test_stream_helper_assembles_the_final_response(client, model):
    kw = {} if model == "text" else {"tools": TOOLS}
    with client.responses.stream(model=model, input="hi", **kw) as s:
        final = s.get_final_response()
    assert final.status == "completed"
    if model == "text":
        assert final.output_text == "Hello from the fake upstream."
    else:
        assert [c[2]["city"] for c in calls(final)] == (["Paris"] if model == "tool" else ["Paris", "Tokyo"])


def test_structured_output_parses(client):
    r = client.responses.parse(model="structured", input="hi", text_format=Weather)
    assert r.output_parsed == Weather(city="Paris", temperature_c=18)


def test_structured_output_parses_from_the_stream_helper(client):
    with client.responses.stream(model="structured", input="hi", text_format=Weather) as s:
        final = s.get_final_response()
    assert final.output_parsed == Weather(city="Paris", temperature_c=18)
