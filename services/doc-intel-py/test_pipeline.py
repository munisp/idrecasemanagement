# Author: Patrick Munis at newwave
"""Pipeline stage tests — heavy models (docling/paddleocr) and the OpenAI
client are stubbed; the endpoint under test is the LOCAL Ollama, never a
network service."""

import sys
import time
import types

import pytest

import pipeline as pl


# --- classify --------------------------------------------------------------

def test_classify_strong_signal_wins():
    dtype, score, margin = pl.classify_text(
        "eob.pdf", "Explanation of Benefits. Allowed amount: $120.00. Patient responsibility applies.")
    assert dtype == "eob"
    assert score >= pl.CLASSIFY_MIN_SCORE


def test_classify_no_signal_is_unrelated():
    dtype, score, margin = pl.classify_text("menu.pdf", "today's specials: soup, salad, sandwich")
    assert dtype == "unrelated"
    assert score == 0


def test_stage_classify_flags_thin_margin():
    ctx = pl.stage_classify({"filename": "x.pdf",
                             "text": "determination and claim number and cpt"}, {})
    assert "classify_ambiguous" in ctx


# --- model singletons --------------------------------------------------------

def test_model_singleton_builds_once_even_under_threads():
    pl._MODEL_CACHE.clear()
    builds = []

    def factory():
        builds.append(1)
        time.sleep(0.02)  # widen the race window
        return object()

    from concurrent.futures import ThreadPoolExecutor
    with ThreadPoolExecutor(max_workers=8) as pool:
        objs = list(pool.map(lambda _: pl._model(("test", 1), factory), range(16)))
    assert len(builds) == 1
    assert all(o is objs[0] for o in objs)


def test_model_cache_keys_by_config():
    pl._MODEL_CACHE.clear()
    a = pl._model(("k", True), lambda: "A")
    b = pl._model(("k", False), lambda: "B")
    assert a == "A" and b == "B"


# --- pipeline spec cache -----------------------------------------------------

def test_load_pipeline_caches_and_invalidates_on_mtime(tmp_path):
    p = tmp_path / "spec.yaml"
    p.write_text("stages: []\n")
    s1 = pl.load_pipeline(str(p))
    s2 = pl.load_pipeline(str(p))
    assert s1 is s2  # cached object, not a re-parse
    time.sleep(0.02)
    p.write_text("stages: [{name: classify}]\n")
    import os
    os.utime(str(p), (time.time() + 5, time.time() + 5))
    s3 = pl.load_pipeline(str(p))
    assert s3["stages"] == [{"name": "classify"}]


# --- verify / grounding ------------------------------------------------------

def test_grounded_tolerates_punctuation_variance():
    hay = "claim number: abc-12345, billed $1,234.56"
    squashed = pl._grounded.__defaults__  # not used; explicit below
    import re
    hs = re.sub(r"[^a-z0-9]", "", hay)
    assert pl._grounded("ABC 12345", hay, hs)
    assert pl._grounded("$1234.56", hay, hs)
    assert not pl._grounded("ZZZ-999", hay, hs)


def test_stage_verify_drops_ungrounded_from_trusted_normalized():
    ctx = {
        "markdown": "billed amount $500.00 for CPT 99213",
        "extracted": {"billed_amount_usd": 500.0, "qpa_usd": 9999.0},
        "normalized": {"billed_amount_usd": 500.0, "qpa_usd": 9999.0},
    }
    ctx = pl.stage_verify(ctx, {})
    assert ctx["field_confidence"]["billed_amount_usd"] == "high"
    assert ctx["field_confidence"]["qpa_usd"] == "low"
    assert "qpa_usd" in ctx["ungrounded_fields"]
    assert "qpa_usd" not in ctx["normalized"]
    assert ctx["normalized"]["billed_amount_usd"] == 500.0


# --- normalization -----------------------------------------------------------

def test_norm_amount_and_date():
    assert pl._norm_amount("$1,234.56") == 1234.56
    assert pl._norm_amount("garbage") is None
    assert pl._norm_date("January 5, 2026") == "2026-01-05"
    assert pl._norm_date("01/05/26") == "2026-01-05"
    assert pl._norm_date("2026-13-45") is None


def test_merge_extractions_first_non_null_and_list_union():
    merged = pl._merge_extractions(
        [{"a": 1, "b": ["x", "y"], "c": None},
         {"a": 2, "b": ["y", "z"], "c": "seen"}],
        ["a", "b", "c"])
    assert merged == {"a": 1, "b": ["x", "y", "z"], "c": "seen"}


# --- VLM extraction: local Ollama stubbed ------------------------------------

def _stub_openai(monkeypatch):
    """stage_vlm_extract builds its client via `from openai import OpenAI`;
    inject a fake module so no real client (or network) exists."""
    fake = types.ModuleType("openai")

    class OpenAI:  # noqa: D401 - test stub
        def __init__(self, **kwargs):
            self.kwargs = kwargs

    fake.OpenAI = OpenAI
    monkeypatch.setitem(sys.modules, "openai", fake)


def _long_ctx(monkeypatch, n_chunks=4):
    monkeypatch.setattr(pl, "_chunk_markdown",
                        lambda md, n: [f"chunk-{i} billed amount ${100+i}.00" for i in range(n_chunks)])
    return {"markdown": "x" * 50, "doc_type": "idr_claim", "pages": []}


_SCHEMAS = {"idr_claim": {"fields": ["billed_amount_usd", "claim_number"]}}


def test_vlm_chunks_run_concurrently_and_merge_in_order(monkeypatch):
    _stub_openai(monkeypatch)
    pl._MODEL_CACHE.clear()
    calls = []

    def fake_call(client, model, content, max_tokens):
        import re as _re
        calls.append(time.monotonic())
        time.sleep(0.15)  # simulate Ollama round-trip
        m = _re.search(r"section (\d+) of", content[0]["text"])
        i = int(m.group(1)) - 1
        return {"_in_domain": True, "billed_amount_usd": 100 + i,
                "claim_number": f"C{i}"}

    monkeypatch.setattr(pl, "_vlm_call", fake_call)
    ctx = _long_ctx(monkeypatch)
    t0 = time.monotonic()
    ctx = pl.stage_vlm_extract(ctx, {"endpoint": "http://ollama:11434/v1",
                                     "model": "qwen2.5:7b-instruct",
                                     "parallel_chunks": 4,
                                     "chunk_chars": 10}, _SCHEMAS)
    elapsed = time.monotonic() - t0
    assert elapsed < 0.45  # 4 x 0.15s serial would be 0.60s+
    # merge is order-deterministic: first non-null wins -> chunk 0's amount
    assert ctx["extracted"]["billed_amount_usd"] == 100
    assert ctx["in_domain"] is True


def test_vlm_parallel_default_is_conservative_for_local_ollama(monkeypatch):
    """Without explicit config the concurrency default must be gentle —
    the endpoint is the shared local Ollama, not OpenAI."""
    _stub_openai(monkeypatch)
    pl._MODEL_CACHE.clear()
    inflight = {"cur": 0, "max": 0}

    def fake_call(client, model, content, max_tokens):
        inflight["cur"] += 1
        inflight["max"] = max(inflight["max"], inflight["cur"])
        time.sleep(0.1)
        inflight["cur"] -= 1
        return {"_in_domain": True, "billed_amount_usd": 1}

    monkeypatch.setattr(pl, "_vlm_call", fake_call)
    monkeypatch.delenv("VLM_PARALLEL_CHUNKS", raising=False)
    ctx = _long_ctx(monkeypatch, n_chunks=6)
    pl.stage_vlm_extract(ctx, {"endpoint": "http://ollama:11434/v1",
                               "model": "m", "chunk_chars": 10}, _SCHEMAS)
    assert inflight["max"] <= 2


def test_vlm_out_of_domain_short_circuits(monkeypatch):
    _stub_openai(monkeypatch)
    pl._MODEL_CACHE.clear()
    monkeypatch.setattr(pl, "_vlm_call",
                        lambda *a, **k: {"_in_domain": False, "billed_amount_usd": None})
    ctx = _long_ctx(monkeypatch, n_chunks=1)
    ctx = pl.stage_vlm_extract(ctx, {"endpoint": "http://x/v1", "model": "m",
                                     "chunk_chars": 10}, _SCHEMAS)
    assert ctx["in_domain"] is False


def test_vlm_client_cached_per_endpoint(monkeypatch):
    _stub_openai(monkeypatch)
    pl._MODEL_CACHE.clear()
    monkeypatch.setattr(pl, "_vlm_call",
                        lambda *a, **k: {"_in_domain": True})
    cfg = {"endpoint": "http://ollama:11434/v1", "model": "m", "chunk_chars": 10}
    pl.stage_vlm_extract(_long_ctx(monkeypatch, 1), cfg, _SCHEMAS)
    pl.stage_vlm_extract(_long_ctx(monkeypatch, 1), cfg, _SCHEMAS)
    clients = [k for k in pl._MODEL_CACHE if k[0] == "vlm_client"]
    assert len(clients) == 1


# --- scan quality (cv2 available, no paddle needed) --------------------------

def test_assess_page_quality_flags_blur_not_crisp():
    from PIL import Image, ImageDraw, ImageFilter, ImageFont
    # NB: int fill on an RGB image is a packed color (255 -> red), not white
    crisp = Image.new("RGB", (1000, 1400), (255, 255, 255))
    d = ImageDraw.Draw(crisp)
    try:
        f = ImageFont.truetype("/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf", 28)
    except OSError:
        f = ImageFont.load_default()
    for y in range(60, 1300, 44):
        d.text((50, y), "Billed amount $1,234.56  CPT 99213  NPI 1234567890",
               font=f, fill=(0, 0, 0))
    blurry = crisp.filter(ImageFilter.GaussianBlur(6))
    q_crisp = pl.assess_page_quality(crisp)
    q_blur = pl.assess_page_quality(blurry)
    assert q_crisp["blur"] > q_blur["blur"]
    assert q_blur["poor"] is True
    assert q_crisp["poor"] is False


# --- tenant schema overrides --------------------------------------------------

def test_run_pipeline_merges_schema_overrides(monkeypatch):
    """NG Program Manifest schemas must SHADOW same-named built-ins and extend
    with new ones, without touching the pipeline spec on disk."""
    captured = {}
    fake_spec = {"stages": [{"name": "vlm_extract", "enabled": True}],
                 "schemas": {"idr_claim": {"fields": {"builtin": {}}}}}
    monkeypatch.setattr(pl, "load_pipeline", lambda: fake_spec)
    def fake_extract(ctx, cfg, schemas):
        captured["schemas"] = schemas
        return ctx
    monkeypatch.setattr(pl, "stage_vlm_extract", fake_extract)
    pl.run_pipeline({}, schema_overrides={"idr_claim": {"fields": {"tenant": {}}},
                                                "custom_doc": {"fields": {"x": {}}}})
    assert captured["schemas"]["idr_claim"]["fields"] == {"tenant": {}}  # shadowed
    assert "custom_doc" in captured["schemas"]                            # extended
    # no overrides -> built-ins pass through untouched
    captured.clear()
    pl.run_pipeline({})
    assert captured["schemas"] == fake_spec["schemas"]


# --- lazy page rasterization -------------------------------------------------

_TINY_PDF = b"""%PDF-1.4
1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj
2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj
3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>endobj
4 0 obj<</Length 58>>stream
BT /F1 24 Tf 100 700 Td (Billed $500.00 CPT 99213) Tj ET
endstream
endobj
5 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj
trailer<</Root 1 0 R>>
%%EOF"""


def test_ensure_pages_renders_pdf_lazily_and_caches():
    pypdfium2 = pytest.importorskip("pypdfium2")
    ctx = {"raw_bytes": _TINY_PDF, "content_type": "application/pdf", "pages": []}
    pages = pl.ensure_pages(ctx)
    assert len(pages) == 1
    assert ctx["pages"] is pages
    again = pl.ensure_pages(ctx)
    assert again is pages  # no second render


def test_ensure_pages_noop_for_non_pdf():
    ctx = {"raw_bytes": b"not a pdf", "content_type": "text/plain", "pages": []}
    assert pl.ensure_pages(ctx) == []


# --- OCR stage batching (paddleocr stubbed) ---------------------------------

def _stub_paddle(monkeypatch, predict_fn):
    fake = types.ModuleType("paddleocr")

    class PaddleOCR:
        def __init__(self, **kwargs):
            pass
        def predict(self, inp):
            return predict_fn(inp)

    fake.PaddleOCR = PaddleOCR
    monkeypatch.setitem(sys.modules, "paddleocr", fake)
    pl._MODEL_CACHE.clear()


def _ocr_ctx(n_pages=6):
    from PIL import Image
    page = Image.new("RGB", (400, 300), (255, 255, 255))
    return {"pages": [page.copy() for _ in range(n_pages)],
            "raw_bytes": b"\x89PNG\r\n\x1a\n...", "content_type": "image/png"}


def test_ocr_batches_pages(monkeypatch):
    calls = []

    def predict(inp):
        calls.append(inp)
        n = len(inp) if isinstance(inp, list) else 1
        return [{"rec_texts": [f"line-from-{n}-page-batch"]} for _ in range(n)]

    _stub_paddle(monkeypatch, predict)
    ctx = pl.stage_ocr(_ocr_ctx(6), {"batch_pages": 4})
    # 6 pages at batch 4 -> 2 predict calls, both list input
    assert len(calls) == 2
    assert all(isinstance(c, list) for c in calls)
    assert [len(c) for c in calls] == [4, 2]
    assert "line-from-4-page-batch" in ctx["text"]
    assert "line-from-2-page-batch" in ctx["text"]


def test_ocr_falls_back_to_serial_when_batch_rejected(monkeypatch):
    def predict(inp):
        if isinstance(inp, list) and len(inp) > 1:
            raise RuntimeError("this paddle build rejects list input")
        return [{"rec_texts": ["serial-line"]}]

    _stub_paddle(monkeypatch, predict)
    ctx = pl.stage_ocr(_ocr_ctx(3), {"batch_pages": 4})
    assert ctx["text"].count("serial-line") == 3


# --- validate (all-null extraction) ------------------------------------------

def test_validate_flags_all_null_extraction_even_when_classified_confidently():
    # classify_score > 0 (type classification succeeded) but every extracted
    # field came back null -- previously only reachable as a sub-condition
    # of classify_score == 0, so this exact combination never flagged at all
    # and field_confidence ended up {} (nothing to grade), identical to a
    # clean document with nothing to flag.
    ctx = {
        "extracted": {"qpa_usd": None, "claim_number": "", "service_date": None},
        "normalized": {},
        "classify_score": 0.9,
        "doc_type": "eob",
    }
    out = pl.stage_validate(ctx, {}, None)
    assert any(f["issue"].startswith("Extraction returned no usable field values")
               for f in out["findings"])
    assert out["status"] == "ANALYZED_WITH_FINDINGS"


def test_validate_does_not_flag_when_some_fields_extracted():
    ctx = {
        "extracted": {"qpa_usd": 123.45, "claim_number": None},
        "normalized": {"qpa_usd": 123.45},
        "classify_score": 0.9,
        "doc_type": "eob",
    }
    out = pl.stage_validate(ctx, {}, None)
    assert not any(f["issue"].startswith("Extraction returned no usable field values")
                   for f in out["findings"])


# --- OCR accuracy hardening ---------------------------------------------------

def test_ocr_records_recognizer_confidence(monkeypatch):
    def predict(inp):
        n = len(inp) if isinstance(inp, list) else 1
        return [{"rec_texts": ["some readable text here"], "rec_scores": [0.9, 0.8]}
                for _ in range(n)]

    _stub_paddle(monkeypatch, predict)
    ctx = pl.stage_ocr(_ocr_ctx(2), {"batch_pages": 4, "consensus_min_conf": 0.5})
    assert ctx["ocr_confidence"] == pytest.approx(0.85)
    assert len(ctx["ocr_pages"]) == 2
    assert all(p["engine"] == "paddle" for p in ctx["ocr_pages"])
    assert "ocr_low_confidence" not in ctx


def test_ocr_consensus_rescues_empty_paddle_page(monkeypatch):
    def predict(inp):
        n = len(inp) if isinstance(inp, list) else 1
        return [{"rec_texts": [], "rec_scores": []} for _ in range(n)]

    _stub_paddle(monkeypatch, predict)
    monkeypatch.setattr(pl, "_tesseract_text", lambda img: "rescued claim text")
    ctx = pl.stage_ocr(_ocr_ctx(2), {})
    assert "rescued claim text" in ctx["text"]
    assert all(p["engine"] == "tesseract" for p in ctx["ocr_pages"])
    assert ctx["ocr_low_confidence"] is True


def test_ocr_consensus_records_agreement(monkeypatch):
    def predict(inp):
        return [{"rec_texts": ["allowed amount claim number"], "rec_scores": [0.6]}]

    _stub_paddle(monkeypatch, predict)
    monkeypatch.setattr(pl, "_tesseract_text", lambda img: "allowed amount claim number")
    ctx = pl.stage_ocr(_ocr_ctx(1), {"consensus_min_conf": 0.75})
    assert ctx["ocr_pages"][0]["agreement"] == 1.0
    assert ctx["ocr_pages"][0]["engine"] == "paddle"  # agree -> keep primary


def test_ocr_consensus_absent_when_confident(monkeypatch):
    def predict(inp):
        n = len(inp) if isinstance(inp, list) else 1
        return [{"rec_texts": ["crisp clean text"], "rec_scores": [0.99]} for _ in range(n)]

    _stub_paddle(monkeypatch, predict)
    called = []
    monkeypatch.setattr(pl, "_tesseract_text", lambda img: called.append(1) or "")
    ctx = pl.stage_ocr(_ocr_ctx(2), {"consensus_min_conf": 0.75})
    assert called == []  # second opinion only when actually needed
    assert "ocr_low_confidence" not in ctx


def test_ocr_low_confidence_flag_on_weak_pages(monkeypatch):
    def predict(inp):
        return [{"rec_texts": ["faint but present text here"], "rec_scores": [0.4]}]

    _stub_paddle(monkeypatch, predict)
    monkeypatch.setattr(pl, "_tesseract_text", lambda img: "faint but present text here")
    ctx = pl.stage_ocr(_ocr_ctx(1), {"consensus_min_conf": 0.75})
    assert ctx["ocr_low_confidence"] is True
    assert ctx["ocr_low_confidence_pages"] == [0]


def test_validate_finds_low_ocr_confidence():
    ctx = {"extracted": {"claim_number": "X1"}, "normalized": {},
           "markdown": "claim number X1", "ocr_low_confidence": True,
           "ocr_confidence": 0.42}
    out = pl.stage_validate(pl.stage_verify(ctx, {}), {}, None)
    assert any("OCR confidence" in (f["issue"] or "") for f in out["findings"])


def test_deskew_corrects_small_rotation():
    import cv2
    import numpy as np
    from PIL import Image

    # Horizontal ink bars rotated 5 degrees on white paper.
    canvas = np.full((400, 600, 3), 255, np.uint8)
    for y in range(80, 340, 40):
        cv2.line(canvas, (60, y), (540, y), (0, 0, 0), 6)
    m = cv2.getRotationMatrix2D((300, 200), 5.0, 1.0)
    rotated = cv2.warpAffine(canvas, m, (600, 400), borderValue=(255, 255, 255))
    fixed = pl.deskew_image(Image.fromarray(rotated))
    gray = cv2.cvtColor(np.array(fixed), cv2.COLOR_RGB2GRAY)
    coords = np.column_stack(np.where(gray < 128))
    angle = pl._skew_angle(cv2.minAreaRect(coords)[-1])
    assert abs(angle) < 1.5  # 5 degrees in, sub-1.5 out


def test_deskew_leaves_straight_pages_alone():
    from PIL import Image
    img = Image.new("RGB", (300, 200), (255, 255, 255))
    assert pl.deskew_image(img) is img  # no ink -> untouched


def test_word_overlap():
    assert pl._word_overlap("allowed amount $120", "allowed amount $120") == 1.0
    assert pl._word_overlap("cat dog", "sun moon") == 0.0
    assert 0 < pl._word_overlap("allowed amount claim", "allowed amount number") < 1


def test_vlm_out_of_domain_read_without_underscore(monkeypatch):
    # The deployed model answers "in_domain", not the prompted "_in_domain".
    _stub_openai(monkeypatch)
    pl._MODEL_CACHE.clear()
    monkeypatch.setattr(pl, "_vlm_call",
                        lambda *a, **k: {"in_domain": False, "billed_amount_usd": None})
    ctx = pl.stage_vlm_extract(_long_ctx(monkeypatch, n_chunks=1),
                               {"endpoint": "http://x/v1", "model": "m", "chunk_chars": 10}, _SCHEMAS)
    assert ctx["in_domain"] is False
    assert "in_domain" not in ctx["extracted"]


def test_vlm_rejection_with_image_is_rechecked_text_only(monkeypatch):
    from PIL import Image
    _stub_openai(monkeypatch)
    pl._MODEL_CACHE.clear()
    calls = []

    def fake_call(client, model, content, max_tokens):
        calls.append(len(content))
        if len(content) > 1:  # image attached: the blurry-thumbnail rejection
            return {"in_domain": False, "billed_amount_usd": None}
        return {"in_domain": True, "billed_amount_usd": 1850.0}

    monkeypatch.setattr(pl, "_vlm_call", fake_call)
    ctx = _long_ctx(monkeypatch, n_chunks=1)
    ctx["pages"] = [Image.new("RGB", (800, 1000), "white")]
    ctx = pl.stage_vlm_extract(ctx, {"endpoint": "http://x/v1", "model": "m", "chunk_chars": 10,
                                     "vision": True}, _SCHEMAS)
    assert calls == [2, 1]
    assert ctx["in_domain"] is True
    assert ctx["extracted"]["billed_amount_usd"] == 1850.0


def test_long_document_sections_are_read_without_a_page_picture(monkeypatch):
    # 2026-12-19: each section of a 65-page scan carried a page thumbnail,
    # which cost most of the minute it took and got the section asked twice.
    from PIL import Image
    _stub_openai(monkeypatch)
    pl._MODEL_CACHE.clear()
    calls = []

    def fake_call(client, model, content, max_tokens):
        calls.append(content)
        return {"in_domain": False, "billed_amount_usd": None}

    monkeypatch.setattr(pl, "_vlm_call", fake_call)
    ctx = _long_ctx(monkeypatch, n_chunks=4)
    ctx["pages"] = [Image.new("RGB", (800, 1000), "white")] * 4
    pl.stage_vlm_extract(ctx, {"endpoint": "http://x/v1", "model": "m", "chunk_chars": 10,
                               "vision": True}, _SCHEMAS)
    assert len(calls) == 4                       # once per section, never re-asked
    assert all(len(c) == 1 for c in calls)       # text only
    assert not any("thumbnail" in c[0]["text"] for c in calls)


def test_index_body_dates_are_iso_or_omitted():
    body = pl._index_safe_extracted(
        {"determination_date": "06/15/2026", "service_date": "sometime", "claim_number": "C-1"},
        {"determination_date": "2026-06-15"})
    assert body == {"determination_date": "2026-06-15", "claim_number": "C-1"}


def test_skew_angle_folds_both_opencv_conventions():
    assert abs(pl._skew_angle(-85.0) - 5.0) < 1e-9   # pre-4.5.1 range [-90, 0)
    assert abs(pl._skew_angle(5.0) - 5.0) < 1e-9     # post-4.5.1 range (0, 90]
    assert abs(pl._skew_angle(90.0)) < 1e-9
    assert abs(pl._skew_angle(-90.0)) < 1e-9


def test_eligibility_conflicts_reports_disagreement_once():
    from main import eligibility_conflicts
    current = {"disputed_amount_cents": 185000, "provider_type": "physician_dentist", "contracted": False}
    # same values, or nothing read: no conflict
    assert eligibility_conflicts(current, {"disputed_amount_cents": 185000, "provider_type": None, "contracted": False}, "a.pdf") == []
    found = {"disputed_amount_cents": 3140000, "provider_type": "hospital_inpatient", "contracted": True}
    got = eligibility_conflicts(current, found, "VALID-05.pdf")
    assert [c["field"] for c in got] == ["disputed_amount_cents", "provider_type", "contracted"]
    assert got[0] == {"field": "disputed_amount_cents", "case_value": 185000, "document_value": 3140000, "document": "VALID-05.pdf"}
    # the same disagreement from a re-analysis is not recorded twice
    assert eligibility_conflicts(current, found, "VALID-05.pdf", known=got) == []
    # a case with no value yet has nothing to disagree with (the backfill fills it)
    assert eligibility_conflicts({"disputed_amount_cents": None, "provider_type": "", "contracted": None}, found, "x") == []


def test_provider_type_from_text_reads_only_explicit_codes():
    from main import provider_type_from_text as f
    assert f("Service Date: 03/12/2026 Place of Service: 11 (Office) Network Status: Out-of-network") == "physician_dentist"
    assert f("| Place of Service | 21 (Inpatient Hospital) |") == "hospital_inpatient"
    assert f("24B PLACE OF SERVICE 22") == "hospital_outpatient"
    assert f("POS: 19") == "hospital_outpatient"
    assert f("4 TYPE OF BILL 0111") == "hospital_inpatient"
    assert f("Type of Bill: 131") == "hospital_outpatient"
    # codes that do not state a provider type, and forms with none, stay unknown
    assert f("Place of Service: 41 (Ambulance - Land)") is None
    assert f("Type of Bill 0721") is None   # a dialysis clinic, not a hospital
    assert f("HEALTH INSURANCE CLAIM FORM CMS-1500") is None
    assert f("Explanation of Benefits — physician services") is None
    # labels first, values after (how a form is often read)
    assert f("Service Date:\n\n03/12/2026\n\nPlace of Service:\n\nNetwork Status:\n\nCPT / HCPCS Codes:\n\n11 (Office)\n\nOut-of-network") == "physician_dentist"
    assert f("Place of Service:\n\nDischarge Date:\n\n21 (Inpatient Hospital)") == "hospital_inpatient"
    assert f("Units: 11 (Office visits)") is None   # no place-of-service field on the page
    assert f("") is None and f(None) is None


def test_report_fields_from_documents():
    from main import line_of_business_from as lob, disputed_issue_from as issue, provider_address_from as addr
    assert lob("Florida Medicaid MMA") == "Medicaid"
    assert lob("Medicare Advantage HMO") == "Medicare Advantage"
    assert lob("Medicare Part B") == "Medicare"
    assert lob("Health Insurance Marketplace") == "Marketplace"
    assert lob("Employer group PPO") == "Commercial"
    assert lob("") is None and lob(None) is None and lob("Sunshine Plan") is None
    assert issue(1850.0, 412.0, []) == "Underpayment"
    assert issue(500.0, 0.0, ["CO-29"]) == "Denial"
    assert issue(100.0, 150.0, []) == "Overpayment"
    assert issue(100.0, 100.0, []) is None      # paid in full: nothing to name
    assert issue(None, 412.0, []) is None and issue(1850.0, None, []) is None
    a = addr({"provider_street": "1200 Bayshore Blvd", "provider_city": "Tampa", "provider_state": "fl", "provider_zip": "33606-1234"})
    assert a == {"provider_street": "1200 Bayshore Blvd", "provider_city": "Tampa", "provider_state": "FL", "provider_postal": "33606-1234"}
    # parts that do not fit the report's formats are left out, not stored wrong
    assert addr({"provider_state": "Florida", "provider_zip": "3360", "provider_city": "Tampa"}) == {"provider_city": "Tampa"}
    assert addr({}) == {}


def test_infer_provider_type_from_an_eob():
    from main import infer_provider_type as f
    assert f("Northgate Health, P.C.", "Explanation of Benefits ... Office visit, established patient (99215)")[0] == "physician_dentist"
    assert f("Bayside Dental Associates", "")[0] == "physician_dentist"
    assert f("Jane Roe, M.D.", "")[0] == "physician_dentist"
    assert f("St. Luke's Regional Hospital", "Inpatient admission 02/03/2026, room and board, DRG 470")[0] == "hospital_inpatient"
    assert f("Gulf Coast Medical Center", "Emergency department visit, outpatient")[0] == "hospital_outpatient"
    assert f("St. Luke's Regional Hospital", "claim processed")[0] is None       # a hospital, setting not stated
    assert f("Acme Ambulance Transport", "ground transport A0429")[0] is None
    assert f("", "Office visit 99213")[0] == "physician_dentist"                 # by procedure code alone
    assert f(None, None)[0] is None
    typ, basis = f("Northgate Health, P.C.", "")
    assert "Northgate Health, P.C." in basis
    # an EOB's service lines are rows, not strings (this crashed the read)
    rows = [{"service": "Office visit, established patient (99215)", "billed_amount_usd": 1450.0},
            {"service": "Electrocardiogram (93000)", "billed_amount_usd": 400.0}]
    assert f("Northgate Health, P.C.", "", rows)[0] == "physician_dentist"
    assert f("", "", rows) == ("physician_dentist", "office-visit procedure codes (99202-99215) are billed")


# ---- an EOB in any shape (see also test_eobshape.py) ------------------------

ROWS = [{"date": "03/12/2026", "service": "Office visit, established patient (99215)", "billed_amount_usd": 1450.0},
        {"date": "03/12/2026", "service": "Electrocardiogram (93000)", "billed_amount_usd": 400.0}]


def test_provider_type_and_service_line_for_every_service_line_shape():
    from main import _service_line_from_text, infer_provider_type as f
    for lines in (ROWS, [r["service"] for r in ROWS], "Office visit (99215)\nECG (93000)", ROWS[0],
                  {"service": ["Office visit (99215)", "ECG (93000)"], "billed": [1450, 400]},
                  [None, ROWS], [[ROWS[0]]], {"1": ROWS[0]}):
        assert f("", "", lines)[0] == "physician_dentist", lines
        assert f("", "", [None, lines])[0] == "physician_dentist", lines
    for junk in (None, 5, {}, [], [[]], [{}], {"a": None}, object()):
        assert f(None, None, junk) == (None, "")
        assert f({"name": "Northgate Health, P.C."}, ["x"], junk)[0] == "physician_dentist"
        assert _service_line_from_text(junk) is None
    assert _service_line_from_text(ROWS[0]) is None                      # an office visit is not the ER
    assert _service_line_from_text({"description": "Emergency dept visit", "cpt": "99284"}) == "ER"
    assert _service_line_from_text({"x": "Lab panel", "y": "90.00"}) == "LAB"


def test_network_status_in_every_wording():
    from main import _contracted_from_network_status as f
    for v in ("Out-of-network", "OUT OF NETWORK", "out_of_network", "OON", "Non-Participating", "nonparticipating",
              "Non-Par", "Not contracted", "non-contracted provider", {"status": "Out of Network"}, ["out-of-network"]):
        assert f(v) is False, v
    for v in ("In-network", "IN NETWORK", "INN", "Participating", "PAR", "Contracted", {"value": "in-network"}):
        assert f(v) is True, v
    for v in (None, "", "unknown", True, False, 5, {}, []):
        assert f(v) is None, v


def test_normalize_reads_amounts_dates_and_codes_in_other_wrappings():
    ctx = pl.stage_normalize({"doc_type": "eob", "text": "", "extracted": {
        "billed_amount_usd": "1,850.00 USD", "allowed_amount_usd": {"amount": 412}, "patient_responsibility_usd": [82.4],
        "service_date": "03/12/2026 - 03/14/2026", "determination_date": "Mar. 20, 2026",
        "denial_codes": "CO-45, PR-1", "service_lines": ROWS}}, {})
    n = ctx["normalized"]
    assert (n["billed_amount_usd"], n["allowed_amount_usd"], n["patient_responsibility_usd"]) == (1850.0, 412.0, 82.4)
    assert n["service_date"] == "2026-03-12" and n["determination_date"] == "2026-03-20"
    assert n["denial_codes"] == ["CO-45", "PR-1"]
    assert not ctx["normalize_warnings"]                                  # CO-45 is a real code, not an implausible one


def test_normalize_fills_from_the_page_when_the_model_returned_nothing():
    text = "EXPLANATION OF BENEFITS\nProvider: Northgate Health, P.C.\nTotal Billed: $1,850.00\nTotal Allowed: $412.00\n"
    for extracted in ({}, None, {"billed_amount_usd": None}):               # incl. the extraction stage having failed
        ctx = pl.stage_normalize({"doc_type": "eob", "text": text, "extracted": extracted}, {})
        assert ctx["extracted"]["billed_amount_usd"] == 1850.0 and ctx["normalized"]["billed_amount_usd"] == 1850.0
        assert ctx["extracted"]["provider_name"] == "Northgate Health, P.C."
        assert "billed_amount_usd" in ctx["text_filled_fields"]
    ctx = pl.stage_validate(pl.stage_verify(ctx, {}), {}, None)
    assert any("Read directly from the page" in f["issue"] for f in ctx["findings"])
    assert ctx["field_confidence"]["billed_amount_usd"] == "high"


def test_service_line_rows_are_grounded_by_their_values_and_indexed_as_text():
    text = "03/12/2026 Office visit, established patient (99215) 1,450.00\n03/12/2026 Electrocardiogram (93000) 400.00"
    ctx = pl.stage_verify({"text": text, "extracted": {"service_lines": ROWS}, "normalized": {}}, {})
    assert ctx["field_confidence"]["service_lines"] == "high"
    safe = pl._index_safe_extracted({"service_lines": ROWS, "provider_name": {"name": "X"}, "n": 3}, {})
    assert all(isinstance(x, str) for x in safe["service_lines"]) and safe["provider_name"] == "X" and safe["n"] == 3


def test_vlm_answer_in_another_shape_is_read_onto_the_schema(monkeypatch):
    answer = {"eob": {"claimNumber": "A-1", "totals": {"billed": "$1,850.00"}, "provider": {"name": "Northgate Health, P.C."},
                      "lineItems": ROWS, "in_network": False}}
    monkeypatch.setattr(pl, "_vlm_call", lambda *a, **k: dict(answer))
    monkeypatch.setattr(pl, "_model", lambda key, factory: object())
    ctx = pl.stage_vlm_extract({"doc_type": "eob", "text": "x", "markdown": "x"},
                               {"endpoint": "http://x", "model": "m"},
                               {"eob": {"fields": ["claim_number", "billed_amount_usd", "provider_name",
                                                   "service_lines", "network_status"]}})
    ex = ctx["extracted"]
    assert ex["claim_number"] == "A-1" and ex["billed_amount_usd"] == "$1,850.00"
    assert ex["provider_name"] == "Northgate Health, P.C." and len(ex["service_lines"]) == 2
    assert ex["network_status"] == "Out-of-network"


def test_a_faint_page_with_a_line_taken_for_the_total_is_corrected_and_says_so():
    page = "Office visit, established patient (99215) 1,450.00 330.00 66.00\nElectrocardiogram (93000) 400.00 82.00 16.40\nTotal 1,850.00 412.00 82.40"
    lines = [{"service": "Office visit, established patient (99215)", "billed_amount_usd": 1450.0, "allowed_amount_usd": 330.0, "patient_responsibility_usd": 66.0},
             {"service": "Electrocardiogram (93000)", "billed_amount_usd": 400.0, "allowed_amount_usd": 82.0, "patient_responsibility_usd": 16.4}]
    ctx = {"doc_type": "eob", "text": page, "extracted": {"billed_amount_usd": 1850.0, "allowed_amount_usd": 330.0,
                                                          "patient_responsibility_usd": 66.0, "service_lines": lines}}
    ctx = pl.stage_validate(pl.stage_verify(pl.stage_normalize(ctx, {}), {}), {}, None)
    assert ctx["extracted"]["allowed_amount_usd"] == 412.0 and ctx["normalized"]["allowed_amount_usd"] == 412.0
    assert ctx["normalized"]["patient_responsibility_usd"] == 82.4
    said = " ".join(f["issue"] for f in ctx["findings"])
    assert "first read as $330.00" in said and "$412.00" in said and ctx["status"] == "ANALYZED_WITH_FINDINGS"


def test_an_unreadable_page_is_called_unreadable_not_unrelated():
    base = {"extracted": {"billed_amount_usd": None}, "in_domain": False, "text": "~~ .. ,,"}
    faint = pl.stage_validate(dict(base, scan_quality_poor=True, ocr_low_confidence=True, ocr_confidence=0.28), {}, None)
    assert faint["doc_type"] == "unreadable"
    assert any("could not be read well enough" in f["issue"] for f in faint["findings"])
    assert not any("not related to medical billing" in f["issue"] for f in faint["findings"])
    clear = pl.stage_validate(dict(base), {}, None)                    # a legible page about something else
    assert clear["doc_type"] == "unrelated" and any("not related to medical billing" in f["issue"] for f in clear["findings"])


def test_an_office_letter_named_by_its_wording_is_not_made_unrelated_by_the_model():
    # The office's cover letter to the Agency holds only names and addresses; the model votes it off-topic.
    ctx = {"doc_type": "fl_cover_letter", "classify_score": 12, "in_domain": False, "extracted": {}, "text": "cover"}
    out = pl.stage_validate(ctx, {}, None)
    assert out["doc_type"] == "fl_cover_letter"
    assert not any("not related to medical billing" in f["issue"] for f in out["findings"])
    weak = pl.stage_validate({"doc_type": "fl_cover_letter", "classify_score": 2, "in_domain": False, "extracted": {}, "text": "x"}, {}, None)
    assert weak["doc_type"] == "unrelated"  # one stray phrase is not enough to overrule the model


# --- deterministic field extraction (stage_fields) --------------------------

import fields as _fields


BILL_TEXT = """
Bright Path Surgery Center
Statement Date: 03/15/2026
Claim Number: CLM-88420317
Rendering Provider NPI: 1234567893
TIN: 59-1234567
Date of Service: 2026-02-28
CPT 99283   Emergency dept visit        $450.00
CPT 70450   CT head                     $1,250.00
Total Billed: $1,700.00
Patient Responsibility: $340.00
"""


def test_extract_fields_amounts_and_dates():
    f = _fields.extract_fields(BILL_TEXT)
    labels = {a["label"]: a["cents"] for a in f["amounts"]}
    assert labels["total billed"] == 170000
    assert labels["patient responsibility"] == 34000
    dates = {d["label"]: d["iso"] for d in f["dates"]}
    assert dates["statement date"] == "2026-03-15"
    assert dates["date of service"] == "2026-02-28"


def test_extract_fields_identifiers_and_codes():
    f = _fields.extract_fields(BILL_TEXT)
    assert f["identifiers"]["npi"]["value"] == "1234567893"
    assert f["identifiers"]["npi"]["luhn_valid"] is True
    assert f["identifiers"]["tin"] == "591234567"
    assert f["identifiers"]["claim_number"] == "CLM-88420317"
    assert "99283" in f["cpt_codes"]


def test_extract_fields_empty_text():
    f = _fields.extract_fields("")
    assert f["amounts"] == [] and f["dates"] == [] and f["identifiers"] == {}


def test_npi_luhn_check():
    assert _fields.valid_npi("1234567893") is True   # canonical CMS example
    assert _fields.valid_npi("1234567890") is False
    assert _fields.valid_npi("123") is False


def test_cross_check_flags_bad_npi():
    f = {"identifiers": {"npi": {"value": "1234567890", "luhn_valid": False}}, "amounts": []}
    issues = _fields.cross_check(f)
    assert any("Luhn" in i for i in issues)


def test_cross_check_conflicting_totals():
    f = {"identifiers": {}, "amounts": [
        {"label": "total billed", "cents": 100000},
        {"label": "total due", "cents": 90000},
    ]}
    issues = _fields.cross_check(f)
    assert any("Conflicting total" in i for i in issues)


def test_stage_fields_docked_in_pipeline(monkeypatch):
    ctx = {"text": BILL_TEXT}
    out = pl.stage_fields(ctx, {})
    assert out["extracted_fields"]["identifiers"]["tin"] == "591234567"
    # clean document: no check issues
    assert out["field_check_issues"] == []


def test_validate_surfaces_field_check_issues():
    ctx = {"extracted": {}, "field_check_issues": ["NPI 1234567890 fails Luhn checksum"]}
    out = pl.stage_validate(ctx, {}, None)
    assert any("Luhn" in f["issue"] for f in out["findings"])
    assert out["status"] == "ANALYZED_WITH_FINDINGS"


def test_a_per_field_answer_keeps_its_probabilities_and_is_shaped(monkeypatch):
    answer = {"_in_domain": True, "billed_amount_usd": {"value": "$1,850.00", "probability": 0.9},
              "service_lines": {"value": ROWS, "probability": 0.7}, "provider_name": "Northgate Health, P.C."}
    monkeypatch.setattr(pl, "_vlm_call", lambda *a, **k: dict(answer))
    monkeypatch.setattr(pl, "_model", lambda key, factory: object())
    ctx = pl.stage_vlm_extract({"doc_type": "eob", "text": "x", "markdown": "x"}, {"endpoint": "http://x", "model": "m"},
                               {"eob": {"fields": ["billed_amount_usd", "service_lines", "provider_name"]}})
    ex = ctx["extracted"]
    assert ex["billed_amount_usd"] in ("$1,850.00", 1850.0) and len(ex["service_lines"]) == 2
    assert ex["provider_name"] == "Northgate Health, P.C."
    assert ctx["vlm_field_probability"]["billed_amount_usd"] == 0.9


def test_per_field_questions_never_crowd_out_the_document(monkeypatch):
    sent = []
    monkeypatch.setattr(pl, "_vlm_call", lambda client, model, content, mt: sent.append(content[0]["text"]) or {})
    monkeypatch.setattr(pl, "_model", lambda key, factory: object())
    many = ["claim_number", "billed_amount_usd", "allowed_amount_usd", "patient_responsibility_usd", "provider_name",
            "payer_name", "service_date", "determination_date", "denial_codes", "service_lines", "network_status",
            "cms_case_number", "plan_paid_usd"]
    pl.stage_vlm_extract({"doc_type": "eob", "text": "DOCUMENT-BODY-MARKER", "markdown": "DOCUMENT-BODY-MARKER"},
                         {"endpoint": "http://x", "model": "m"}, {"eob": {"fields": many}})
    assert "DOCUMENT-BODY-MARKER" in sent[0]
    few = ["claim_number", "billed_amount_usd"]
    sent.clear()
    pl.stage_vlm_extract({"doc_type": "eob", "text": "DOCUMENT-BODY-MARKER", "markdown": "DOCUMENT-BODY-MARKER"},
                         {"endpoint": "http://x", "model": "m"}, {"eob": {"fields": few}})
    assert "DOCUMENT-BODY-MARKER" in sent[0]


# ---- faint-fax fixes ---------------------------------------------------------

def test_an_upside_down_page_is_turned_the_right_way_up():
    from PIL import Image, ImageDraw, ImageFont
    pytest = __import__("pytest")
    try:
        font = ImageFont.truetype("DejaVuSans.ttf", 34)
    except OSError:
        pytest.skip("no TrueType font to draw a test page")
    page = Image.new("L", (1700, 2200), 255)
    d = ImageDraw.Draw(page)
    for i, line in enumerate(["EXPLANATION OF BENEFITS", "Claim Number: LOA-2026-007731",
                              "Provider: Lakeview Orthopedic Associates", "Service Date: 04/22/2026",
                              "This is not a bill. Keep this statement for your records."] * 6):
        d.text((120, 120 + i * 60), line, fill=0, font=font)
    fixed, turned = pl.upright(page.rotate(180))
    if turned == 0 and pl.upright(page)[1] == 0:
        try:
            import pytesseract
            pytesseract.get_tesseract_version()
        except Exception:
            pytest.skip("tesseract not installed")
    assert turned == 180
    assert pl.upright(page)[1] == 0                                  # an upright page is left alone
    assert pl.upright(page.rotate(90, expand=True))[1] == 90         # turned a quarter: turned back


def test_a_model_timeout_leaves_the_document_for_re_reading(monkeypatch):
    class APITimeoutError(Exception):
        pass
    def boom(ctx, cfg, schemas):
        raise APITimeoutError("Request timed out.")
    monkeypatch.setattr(pl, "stage_vlm_extract", boom)
    spec = {"stages": [{"name": "vlm_extract"}], "schemas": {}}
    monkeypatch.setattr(pl, "load_pipeline", lambda *a, **k: spec)
    with pytest.raises(pl.ModelUnavailable):
        pl.run_pipeline({"text": "x"})
    # a bad answer (not a transport failure) is still just a skipped stage
    monkeypatch.setattr(pl, "stage_vlm_extract", lambda *a: (_ for _ in ()).throw(ValueError("not JSON")))
    ctx = pl.run_pipeline({"text": "x"})
    assert any("stage failed" in f["issue"] for f in ctx["findings"])


def test_a_badly_scanned_page_with_nothing_found_is_unreadable_not_unrelated():
    ctx = pl.stage_validate({"extracted": {}, "classify_score": 0, "ocr_low_confidence": True, "text": "~~"}, {}, None)
    assert ctx["doc_type"] == "unreadable"
    assert not any("mis-upload" in f["issue"] for f in ctx["findings"])


def test_turned_pages_are_reported():
    ctx = pl.stage_validate({"extracted": {"billed_amount_usd": 10.0}, "pages_turned": [(1, 180)], "text": "Billed 10.00"}, {}, None)
    assert any("upside down and was turned" in f["issue"] for f in ctx["findings"])


def test_a_crooked_page_is_straightened_and_a_straight_one_left_alone():
    from PIL import Image, ImageDraw, ImageFont
    try:
        font = ImageFont.truetype("DejaVuSans.ttf", 30)
    except OSError:
        pytest.skip("no TrueType font to draw a test page")
    page = Image.new("L", (1700, 2200), 255)
    d = ImageDraw.Draw(page)
    for i in range(28):
        d.text((120, 120 + i * 70), f"Line {i}: Office visit 99215 billed $1,450.00 allowed $330.00", fill=0, font=font)
    assert pl.skew_degrees(page) == 0.0
    crooked = page.rotate(-5, resample=Image.BICUBIC, fillcolor=255)
    assert abs(abs(pl.skew_degrees(crooked)) - 5) <= 0.5
    fixed, done = pl.straighten_pages([crooked, page])
    assert [p for p, _ in done] == [1] and abs(pl.skew_degrees(fixed[0])) <= 0.5
    ctx = pl.stage_validate({"extracted": {"billed_amount_usd": 1.0}, "pages_straightened": [(1, -5.0)], "text": "1.00"}, {}, None)
    assert any("crooked (5.0°)" in f["issue"] for f in ctx["findings"])


def test_package_fields_reads_what_a_filing_document_states():
    from main import package_fields as f
    eob = ("EXPLANATION OF BENEFITS\nSunshine Health Plan - Remittance Advice\n"
           "Claim Number: TPA-TEST-55021   Member ID: TSTMBR-7781\n"
           "Service Date: 08/14/2026   Procedure: CPT 99285 Emergency dept visit\n"
           "Determination Date: 09/18/2026\nNetwork Status: Out-of-Network\n")
    got = f(eob)
    assert got["service_date"] == "2026-08-14" and got["determination_date"] == "2026-09-18"
    assert got["contracted"] is False
    bill = ("ITEMIZED BILL - UB-04 Summary\nProvider: Gulf Coast Emergency Physicians  NPI 1234567893\n"
            "Patient: TEST PATIENT   Service Date: 08/14/2026\nPlace of Service: 23\n")
    got = f(bill)
    assert got["provider_type"] == "physician_dentist" and got["provider_type_basis"].startswith("provider is a professional practice")
    assert got["provider_npi"] == "1234567893" and "contracted" not in got and "determination_date" not in got


def test_package_fields_states_nothing_it_does_not_read():
    from main import package_fields as f
    assert f("") == {}
    assert f("OPEN NEGOTIATION NOTICE\nThe parties negotiated in good faith.") == {}


def test_filing_fields_read_what_the_filing_form_asks():
    from main import package_fields as f
    eob = ("Sunshine Health Plan - Remittance Advice\nEXPLANATION OF BENEFITS\n"
           "Claim Number: TPA-TEST-55021   Member ID: TSTMBR-7781\nNAIC: 12345\n"
           "Total Billed: $2,450.00\nPlan Paid: $600.00\nClaims email: Claims@SunshineHealth.example\n"
           "Provider: Gulf Coast Emergency Physicians  NPI 1234567893\n")
    got = f(eob)
    assert got["payer_name"] == "Sunshine Health Plan"
    assert got["payer_email"] == "claims@sunshinehealth.example" and got["payer_naic"] == "12345"
    assert got["billed_cents"] == 245000 and got["paid_cents"] == 60000
    assert got["provider_name"] == "Gulf Coast Emergency Physicians"
    form = "Health Plan: Bay Health Plan\nAmount in dispute: $1,850.00\n"
    got = f(form)
    assert got["payer_name"] == "Bay Health Plan" and got["disputed_cents"] == 185000


def test_filing_fields_never_guess():
    from main import filing_fields as f
    # An unlabelled amount and a personal address are not read as the plan's.
    got = f("We spoke on the phone about $500.00 and wrote to jane.doe@gmail.com.")
    assert "billed_cents" not in got and "payer_email" not in got and "payer_name" not in got


ER_NOTE = ("Emergency department record. Diagnosis: acute appendicitis with peritonitis. CT scan of the abdomen "
           "performed, laparoscopic appendectomy, treated with piperacillin-tazobactam. History of asthma.")


def test_classify_a_clinical_record_as_medical_records():
    dtype, score, _ = pl.classify_text("upload.pdf", ER_NOTE)
    assert dtype == "medical_records" and score >= 3


def test_an_eob_stays_an_eob_beside_the_clinical_signals():
    eob = "EXPLANATION OF BENEFITS. Remittance advice. Allowed amount $600. Patient responsibility $50. Diagnosis: sepsis."
    assert pl.classify_text("eob.pdf", eob)[0] == "eob"


def test_validate_keeps_a_clinical_record_the_model_called_off_topic():
    # The model's relevance vote judged by billing vocabulary: a plain ER note has none, and was flagged
    # "not related to medical billing — possible mis-upload".
    ctx = {"extracted": {"claim_number": None, "qpa_usd": None}, "normalized": {}, "in_domain": False,
           "doc_type": "medical_records", "classify_score": 7}
    out = pl.stage_validate(ctx, {}, None)
    assert out["doc_type"] == "medical_records"
    assert not any("mis-upload" in f["issue"] or "no usable field values" in f["issue"] for f in out["findings"])


def test_validate_still_flags_a_weakly_clinical_page_the_model_rejected():
    ctx = {"extracted": {}, "normalized": {}, "in_domain": False, "doc_type": "medical_records", "classify_score": 2}
    out = pl.stage_validate(ctx, {}, None)
    assert out["doc_type"] == "unrelated"
