"""orjson is no longer shipped in this image (GHSA-x24x-6cph-g679).

Every orjson release up to 3.13.0 has an out-of-bounds write in its compact
serializer and no fixed version exists. Our server code never used it; it was
pinned for notebook users and pulled in by kaleido 1.3.0. kaleido 1.5.2 drops
that dependency, so the image ships without orjson. User code can still
``pip install orjson`` if it needs it.
"""

import importlib.metadata
import importlib.util

import plotly.graph_objects as go
import plotly.io as pio


def test_orjson_is_not_installed():
    assert importlib.util.find_spec("orjson") is None


def test_plotly_and_kaleido_still_import():
    import kaleido  # noqa: F401

    assert importlib.metadata.version("kaleido") == "1.5.2"
    fig = go.Figure(go.Scatter(x=[0, 1], y=[0, 1]))
    # plotly's JSON path falls back to the standard library without orjson.
    assert '"type":"scatter"' in pio.to_json(fig, engine="json").replace(" ", "")
