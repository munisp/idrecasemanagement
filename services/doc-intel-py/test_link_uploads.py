"""Files received by a secure upload link are sealed piece by piece; they were read as one sealed file and refused."""
import base64
import io
import types

import pytest

import main

KEY = "fl/cases/c1/share-1.enc"


@pytest.fixture
def store(monkeypatch):
    """An object store with one object, and a vault that opens a sealed text only under the key it was sealed with."""
    held = {}

    def opened(_url, json, **_):
        key, _, pt = base64.b64decode(json["data_b64"]).partition(b"|")
        if key.decode() != json["key"]:
            raise ValueError("422 from the vault")
        return types.SimpleNamespace(raise_for_status=lambda: None,
                                     json=lambda: {"data_b64": base64.b64encode(pt).decode()})

    monkeypatch.setattr(main, "minio", types.SimpleNamespace(get_object=lambda _b, _k: io.BytesIO(held["object"])))
    monkeypatch.setattr(main.httpx, "post", opened)
    return held


def sealed(*pieces):
    cts = [f"{KEY}#part-{n}|".encode() + pt for n, pt in enumerate(pieces, 1)]
    return b"".join(cts), [{"n": n, "sealed_bytes": len(ct)} for n, ct in enumerate(cts, 1)]


@pytest.mark.parametrize("pieces", [[b"one piece"], [b"first, ", b"second, ", b"third"]])
def test_pieces_are_opened_under_their_own_keys_and_joined(store, pieces):
    store["object"], parts = sealed(*pieces)
    assert main.fetch_and_decrypt("fl", KEY, parts) == b"".join(pieces)


def test_a_file_sealed_whole_still_opens(store):
    store["object"] = KEY.encode() + b"|whole"
    assert main.fetch_and_decrypt("fl", KEY) == b"whole"


def test_a_missing_piece_is_an_error_not_a_shorter_file(store):
    store["object"], parts = sealed(b"first", b"second")
    with pytest.raises(ValueError, match="does not match its list of pieces"):
        main.fetch_and_decrypt("fl", KEY, parts[:1])


def test_only_case_documents_have_pieces():
    assert main.sealed_parts({"tenant": "fl", "doc_id": "d"}, "application") is None
