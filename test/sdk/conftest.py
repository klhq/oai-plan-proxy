"""Start the proxy in front of the scripted upstream for the SDK tests.

The Go program in this folder serves the proxy handler on a local port and
plays a scripted upstream answer chosen by the request's model name. Set
OAI_PLAN_PROXY_SDK_URL to the /v1 base URL of one already running to skip
building it here.
"""

import os
import subprocess
from pathlib import Path

import openai
import pytest

HERE = Path(__file__).parent

# The key the Go program expects. It guards nothing: the proxy only ever
# reaches the fake upstream.
API_KEY = "sdk-test-key"


@pytest.fixture(scope="session")
def base_url(tmp_path_factory):
    if url := os.environ.get("OAI_PLAN_PROXY_SDK_URL"):
        yield url
        return
    binary = tmp_path_factory.mktemp("bin") / "sdk-proxy"
    subprocess.run(["go", "build", "-o", str(binary), "."], cwd=HERE, check=True)
    proc = subprocess.Popen([str(binary)], stdout=subprocess.PIPE, text=True)
    try:
        line = proc.stdout.readline().strip()
        if not line.startswith("http://"):
            pytest.fail(f"the SDK test proxy did not start: first line {line!r}")
        yield line
    finally:
        proc.terminate()
        proc.wait(timeout=10)


@pytest.fixture
def client(base_url):
    """A client that never retries, so each test sees the first answer."""
    with openai.OpenAI(base_url=base_url, api_key=API_KEY, max_retries=0) as c:
        yield c


class Counted:
    """A client with the SDK's default retries that counts what it sends."""

    def __init__(self, base_url):
        self.requests = []
        http = openai.DefaultHttpxClient(event_hooks={"request": [self.requests.append]})
        self.client = openai.OpenAI(base_url=base_url, api_key=API_KEY, max_retries=2, http_client=http)


@pytest.fixture
def counted(base_url):
    c = Counted(base_url)
    yield c
    c.client.close()


def strict(obj):
    """Validate an SDK object against its own model.

    The SDK builds response objects without validation, so a missing
    required field or a wrong type would otherwise pass unnoticed.
    """
    return type(obj).model_validate(obj.model_dump(mode="json", exclude_unset=True))
