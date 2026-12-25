import base64

import pytest
from fastapi.testclient import TestClient

from tarmac.gateway.app import create_app


@pytest.fixture
def client(config, catalog, registry, memory, guard):
    app = create_app(config, catalog, registry, lambda: memory, guard, start_worker=False)
    with TestClient(app) as client:
        yield client


def test_models_and_chat(client, mock, catalog):
    assert client.get("/health").json() == {"status": "ok"}
    assert {item["id"] for item in client.get("/v1/models").json()["data"]} == {
        model.id for model in catalog.models
    }
    for model in ("warm-a", "warm-b"):
        response = client.post("/v1/chat/completions", json={
            "model": model, "messages": [{"role": "user", "content": "Hi"}],
            "temperature": 0.3, "max_tokens": 10,
        })
        assert response.status_code == 200
        assert response.json()["choices"][0]["message"]["content"] == f"Mock response from {model}"
        assert mock.invocation_log[-1].payload["temperature"] == 0.3
        assert mock.invocation_log[-1].payload["max_tokens"] == 10


def test_image_and_speech(client):
    image = client.post("/v1/images/generations", json={"model": "exclusive", "prompt": "Forest"})
    assert image.status_code == 200
    assert base64.b64decode(image.json()["data"][0]["b64_json"]).startswith(b"\x89PNG")
    speech = client.post("/v1/audio/speech", json={"model": "speech", "input": "Hello"})
    assert speech.status_code == 200
    assert speech.headers["content-type"] == "audio/wav"
    assert speech.content.startswith(b"RIFF")


def test_transcriptions_all_sources(client, mock):
    url = "/v1/audio/transcriptions"
    response = client.post(url, data={"model": "micro"}, files={"file": ("test.wav", b"wave", "audio/wav")})
    assert response.json() == {"text": "Mock transcription"}
    assert mock.invocation_log[-1].payload["audio"] == b"wave"
    response = client.post(url, json={"model": "micro", "audio_base64": "d2F2ZQ=="})
    assert response.status_code == 200
    assert mock.invocation_log[-1].payload["audio"] == b"wave"
    response = client.post(url, json={"model": "micro", "path": "/input.wav"})
    assert response.status_code == 200
    assert mock.invocation_log[-1].payload["path"] == "/input.wav"
    assert client.post(url, json={"model": "micro", "audio_base64": "!"}).status_code == 422
    assert client.post(url, json={"model": "micro", "audio": "wave"}).status_code == 422


def test_multipart_body_is_bounded(client, monkeypatch):
    monkeypatch.setattr("tarmac.gateway.app.MAX_MULTIPART_BYTES", 256)
    response = client.post("/v1/audio/transcriptions", data={"model": "micro"},
                           files={"file": ("test.wav", bytes(512), "audio/wav")})
    assert response.status_code == 413


def test_control_plane(client, guard, mock):
    load = "/api/models/{}/load"
    unload = "/api/models/{}/unload"
    assert client.post(load.format("missing")).status_code == 404
    assert client.post(load.format("warm-a")).status_code == 200
    guard.mounted = False
    assert client.post(load.format("warm-a")).status_code == 503
    guard.mounted = True
    assert client.post(unload.format("warm-a")).json()["unloaded"]
    assert not client.post(unload.format("warm-a")).json()["unloaded"]
    for model in ("warm-a", "micro"):
        assert client.post(load.format(model)).status_code == 200
    assert client.post("/api/memory/evict-all").json() == {"evicted": ["warm-a"]}
    assert client.post("/api/memory/evict-all?include_micro=true").json() == {"evicted": ["micro"]}
    mock.failure_mode = "invoke"
    assert client.post("/v1/audio/speech", json={"model": "speech", "input": "hi"}).status_code == 502
    assert client.get("/api/status").json()["scheduler"]["loaded_slots"][0]["active_requests"] == 0


def test_jobs_and_status(client):
    assert client.get("/api/jobs/missing").status_code == 404
    assert client.post("/api/jobs", json={"model_id": "micro", "modality": "image"}).status_code == 422
    response = client.post("/api/jobs", json={"model_id": "exclusive", "payload": {"prompt": "forest"}})
    assert response.status_code == 201
    job = response.json()
    assert job["modality"] == "image"
    assert client.get(f"/api/jobs/{job['id']}").json() == job
    assert client.get("/api/jobs?status=queued&limit=1").json() == [job]
    assert client.get("/api/jobs?status=completed").json() == []
    status = client.get("/api/status").json()
    assert status["memory"]["total_gb"] == 64
    assert status["volume"]["healthy"]
    assert status["scheduler"]["allocated_gb"] == 0
    assert status["queued_jobs_count"] == 1


def test_default_gateway_only_exposes_catalog(config, catalog, memory, guard):
    app = create_app(config, catalog, memory_probe=lambda: memory, volume_guard=guard)
    with TestClient(app) as client:
        assert client.get("/v1/models").status_code == 200
        assert client.post("/api/models/warm-a/load").status_code == 503


def test_videos_async_default_and_sync(client, mock):
    endpoint = "/v1/videos/generations"
    payload = {"model": "video", "prompt": "moving clouds", "size": "256x256", "seconds": 2,
               "steps": 4, "seed": 42, "first_frame_path": "/first.png"}
    response = client.post(endpoint, json=payload)
    assert response.status_code == 202
    job = response.json()
    assert (job["model_id"], job["modality"], job["status"], job["progress"]) == ("video", "video", "queued", None)
    assert job["payload"] == {key: value for key, value in payload.items() if key != "model"}
    assert client.get(f"/api/jobs/{job['id']}").json() == job
    response = client.post(endpoint, json={**payload, "async_mode": False})
    assert response.status_code == 200
    assert response.json() == {"mock": True}
    assert mock.invocation_log[-1].payload == job["payload"]
    assert client.post(endpoint, json={**payload, "model": "exclusive"}).status_code == 400
    assert client.post(endpoint, json={**payload, "model": "missing"}).status_code == 404
    assert client.post(endpoint, json={**payload, "seconds": 0}).status_code == 422


def test_invoke_endpoint_supports_json_and_audio(client):
    response = client.post("/api/invoke", json={"model_id": "warm-a", "payload": {}})
    assert response.json()["text"] == "Mock response from warm-a"
    response = client.post("/api/invoke", json={"model_id": "speech", "payload": {"input": "test"}})
    assert response.headers["content-type"] == "audio/wav"
    assert response.headers["x-tarmac-output-path"] == response.headers["x-legion-output-path"]
    assert response.content.startswith(b"RIFF")


def test_ocr_sources_and_model_validation(client, mock):
    url = "/v1/ocr"
    response = client.post(url, json={"model": "ocr", "path": "/document.png", "prompt": "Table Recognition:"})
    assert response.json() == {"text": "Mock OCR"}
    assert mock.invocation_log[-1].payload == {"path": "/document.png", "prompt": "Table Recognition:"}
    response = client.post(url, json={"model": "ocr", "image_base64": "cG5n"})
    assert response.status_code == 200
    assert mock.invocation_log[-1].payload == {"image": b"png"}
    response = client.post(url, data={"model": "ocr", "prompt": "Text Recognition:"},
                           files={"file": ("test.png", b"png", "image/png")})
    assert response.status_code == 200
    assert mock.invocation_log[-1].payload == {"image": b"png", "prompt": "Text Recognition:"}
    assert client.post(url, json={"model": "micro", "path": "/source.png"}).status_code == 400
    assert client.post(url, json={"model": "missing", "path": "/source.png"}).status_code == 404
    assert client.post(url, json={"model": "ocr", "image_base64": "!"}).status_code == 422
    assert client.post(url, json={"model": "ocr", "path": "a", "image_base64": "b"}).status_code == 422
    assert client.post(url, json={"model": "ocr", "path": "a", "prompt": []}).status_code == 422
    assert client.post(url, json={"model": "ocr", "image": "raw"}).status_code == 422
    assert client.post(url, data={"model": "ocr", "path": "a"}).status_code == 415


def test_ocr_upload_limits_and_catalog_metadata(client, monkeypatch):
    monkeypatch.setattr("tarmac.gateway.app.MAX_IMAGE_BYTES", 4)
    url = "/v1/ocr"
    response = client.post(url, json={"model": "ocr", "image_base64": "MTIzNDU="})
    assert response.status_code == 413
    response = client.post(url, data={"model": "ocr"}, files={"file": ("test.png", b"12345", "image/png")})
    assert response.status_code == 413
    response = client.post(url, json={"model": "ocr", "image_base64": "A" * 9000})
    assert response.status_code == 413
    metadata = client.get("/api/models", params={"modality": "ocr"}).json()["data"]
    assert len(metadata) == 1 and metadata[0]["id"] == metadata[0]["modality"] == "ocr"
    assert "engine_config" not in metadata[0]


def test_inference_failure_visible_without_prompt(client, mock):
    mock.failure_mode = "invoke"
    for _ in range(2):
        response = client.post("/v1/chat/completions", json={
            "model": "warm-a", "messages": [{"role": "user", "content": "private test input"}],
        })
        assert response.status_code == 502
    history = client.get("/api/incidents").json()
    assert history["recent"][0]["model"] == "warm-a"
    assert history["recent"][0]["phase"] == "inference"
    assert history["groups"][0]["occurrences"] == 2
    assert "private test input" not in str(history)
