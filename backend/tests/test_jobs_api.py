"""
Tests for /api/jobs router.

Covers: list, get, start sync, start classify, cancel.
Redis / RQ are never touched; patched out entirely.
"""
import uuid
from unittest.mock import patch

import pytest
from sqlalchemy.orm import sessionmaker

from app.models.asset import Asset
from app.models.job_run import JobRun
from app.models.audit_log import AuditLog
from app.models.prompt_run import PromptRun
from app.models.routing_plan import RoutingPlan, RoutingPlanItem
from tests.conftest import TEST_USER_ID, TEST_ADMIN_ID


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

def _make_job(db, job_type="asset_sync", status="queued") -> JobRun:
    from tests.conftest import TEST_USER_ID
    job = JobRun(
        id=str(uuid.uuid4()),
        user_id=TEST_USER_ID,
        job_type=job_type,
        status=status,
        processed_count=0,
        total_count=0,
        success_count=0,
        error_count=0,
        progress_percent=0.0,
        log_lines_json=[],
    )
    db.add(job)
    db.commit()
    db.refresh(job)
    return job


def _make_legacy_job(db, job_type="asset_sync", status="queued") -> JobRun:
    job = JobRun(
        id=str(uuid.uuid4()),
        user_id=None,
        job_type=job_type,
        status=status,
        processed_count=0,
        total_count=0,
        success_count=0,
        error_count=0,
        progress_percent=0.0,
        log_lines_json=[],
    )
    db.add(job)
    db.commit()
    db.refresh(job)
    return job


# ---------------------------------------------------------------------------
# GET /api/jobs
# ---------------------------------------------------------------------------

def test_list_jobs_empty(client):
    r = client.get("/api/jobs")
    assert r.status_code == 200
    assert r.json() == []


def test_list_jobs_returns_all(client, db):
    _make_job(db, "asset_sync", "queued")
    _make_job(db, "classification", "completed")
    r = client.get("/api/jobs")
    assert r.status_code == 200
    assert len(r.json()) == 2


def test_list_jobs_hides_review_only_ai_queries(client, db):
    visible = _make_job(db, "routing_classification", "completed")
    ai_query = _make_job(db, "routing_classification", "completed")
    ai_query.params_json = {
        "asset_ids": ["asset-1"],
        "force": True,
        "review_only": True,
    }
    db.commit()

    r = client.get("/api/jobs")

    assert r.status_code == 200
    assert [job["id"] for job in r.json()] == [visible.id]
    assert client.get(f"/api/jobs/{ai_query.id}").status_code == 200


def test_list_jobs_filter_by_type(client, db):
    _make_job(db, "asset_sync", "queued")
    _make_job(db, "classification", "queued")
    r = client.get("/api/jobs?job_type=asset_sync")
    assert r.status_code == 200
    data = r.json()
    assert len(data) == 1
    assert data[0]["job_type"] == "asset_sync"


def test_list_jobs_filter_by_status(client, db):
    _make_job(db, "asset_sync", "completed")
    _make_job(db, "asset_sync", "failed")
    r = client.get("/api/jobs?status=completed")
    assert r.status_code == 200
    data = r.json()
    assert len(data) == 1
    assert data[0]["status"] == "completed"


def test_list_jobs_limit(client, db):
    for _ in range(5):
        _make_job(db)
    r = client.get("/api/jobs?limit=3")
    assert r.status_code == 200
    assert len(r.json()) == 3


# ---------------------------------------------------------------------------
# GET /api/jobs/{job_id}
# ---------------------------------------------------------------------------

def test_get_job(client, db):
    job = _make_job(db)
    r = client.get(f"/api/jobs/{job.id}")
    assert r.status_code == 200
    data = r.json()
    assert data["id"] == job.id
    assert data["job_type"] == "asset_sync"
    assert data["status"] == "queued"


def test_get_job_not_found(client):
    r = client.get("/api/jobs/nonexistent-id")
    assert r.status_code == 404


def test_get_legacy_unowned_job_not_found(client, db):
    job = _make_legacy_job(db)
    r = client.get(f"/api/jobs/{job.id}")
    assert r.status_code == 404


def test_get_job_fields(client, db):
    job = _make_job(db)
    data = client.get(f"/api/jobs/{job.id}").json()
    for field in ("id", "job_type", "status", "progress_percent",
                  "processed_count", "total_count", "success_count",
                  "error_count", "created_at"):
        assert field in data


# ---------------------------------------------------------------------------
# POST /api/jobs/sync
# ---------------------------------------------------------------------------

def test_start_sync_job(client):
    with patch("app.workers.executor.enqueue") as mock_enqueue:
        r = client.post("/api/jobs/sync")
    assert r.status_code == 200
    data = r.json()
    assert "job_id" in data
    assert data["status"] == "queued"
    mock_enqueue.assert_called_once()


def test_start_sync_job_creates_db_record(client, db):
    with patch("app.workers.executor.enqueue"):
        r = client.post("/api/jobs/sync")
    job_id = r.json()["job_id"]
    job = db.query(JobRun).filter(JobRun.id == job_id).first()
    assert job is not None
    assert job.job_type == "asset_sync"


def test_start_sync_job_persists_route_after_sync(client, db):
    with patch("app.workers.executor.enqueue") as mock_enqueue:
        r = client.post("/api/jobs/sync", json={"scope": "all", "run_routing_after": True})
    assert r.status_code == 200
    job = db.query(JobRun).filter(JobRun.id == r.json()["job_id"]).first()
    assert job.params_json["run_routing_after"] is True
    assert job.params_json["quick_sync"] is False
    assert job.params_json["full_sync"] is False
    assert mock_enqueue.call_args.args[5:8] == (True, False, False)


def test_start_sync_job_persists_full_sync(client, db):
    with patch("app.workers.executor.enqueue") as mock_enqueue:
        r = client.post("/api/jobs/sync", json={"scope": "all", "full_sync": True})

    assert r.status_code == 200
    job = db.query(JobRun).filter(JobRun.id == r.json()["job_id"]).first()
    assert job.params_json["full_sync"] is True
    assert mock_enqueue.call_args.args[6:8] == (True, False)


def test_start_sync_job_persists_quick_sync(client, db):
    with patch("app.workers.executor.enqueue") as mock_enqueue:
        r = client.post("/api/jobs/sync", json={"scope": "all", "quick_sync": True})

    assert r.status_code == 200
    job = db.query(JobRun).filter(JobRun.id == r.json()["job_id"]).first()
    assert job.params_json["quick_sync"] is True
    assert job.params_json["full_sync"] is False
    assert mock_enqueue.call_args.args[6:8] == (False, True)


def test_start_sync_job_rejects_conflicting_modes(client):
    r = client.post(
        "/api/jobs/sync",
        json={"scope": "all", "quick_sync": True, "full_sync": True},
    )

    assert r.status_code == 422


def test_run_asset_sync_enqueues_routing_after_success(db, monkeypatch):
    from app.services.job_progress import JobProgressService
    from app.workers.tasks import run_asset_sync
    from tests.conftest import TEST_USER_ID

    job = JobProgressService(db).create_job(
        "asset_sync",
        params={"scope": "all", "run_routing_after": True},
        user_id=TEST_USER_ID,
    )
    enqueued = []

    class FakeAssetSyncService:
        def __init__(self, *args, **kwargs):
            pass

        def sync_all(self, **kwargs):
            return {
                "synced": 1,
                "created": 1,
                "updated": 0,
                "unchanged": 4,
                "errors": 0,
                "created_asset_ids": ["new-local-id"],
            }

    monkeypatch.setattr("app.workers.tasks.SessionLocal", lambda: db)
    monkeypatch.setattr("app.workers.tasks._get_user_immich_client", lambda *args: object())
    monkeypatch.setattr("app.workers.tasks.AssetSyncService", FakeAssetSyncService)
    monkeypatch.setattr(
        "app.workers.executor.enqueue_routing_classification",
        lambda *args, **kwargs: enqueued.append((args, kwargs)),
    )

    job_id = job.id
    run_asset_sync(job_id, user_id=TEST_USER_ID, run_routing_after=True)

    refreshed = db.query(JobRun).filter(JobRun.id == job_id).first()
    assert refreshed.status == "completed"
    assert refreshed.message == (
        "Sync complete. Hydrated: 1, Created: 1, Updated: 0, Unchanged: 4, "
        "Live Photo motion assets filtered: 0, Errors: 0"
    )
    assert enqueued
    assert enqueued[0][1]["user_id"] == TEST_USER_ID
    assert enqueued[0][1]["asset_ids"] == ["new-local-id"]
    assert enqueued[0][1]["force"] is False


def test_quick_sync_uses_cursor_overlap_and_routes_new_assets(db, monkeypatch):
    from app.models.app_setting import AppSetting
    from app.services.job_progress import JobProgressService
    from app.workers.tasks import run_asset_sync
    from tests.conftest import TEST_USER_ID

    job = JobProgressService(db).create_job(
        "asset_sync",
        params={
            "scope": "all",
            "run_routing_after": True,
            "quick_sync": True,
        },
        user_id=TEST_USER_ID,
    )
    cursor = AppSetting(
        id=str(uuid.uuid4()),
        user_id=TEST_USER_ID,
        key="quick_sync_cursor:all",
        value="2026-10-08T18:00:00Z",
    )
    db.add(cursor)
    db.commit()
    cursor_id = cursor.id
    sync_kwargs = {}
    enqueued = []

    class FakeAssetSyncService:
        def __init__(self, *args, **kwargs):
            pass

        def sync_all(self, **kwargs):
            sync_kwargs.update(kwargs)
            return {
                "synced": 1,
                "created": 1,
                "updated": 0,
                "unchanged": 0,
                "errors": 0,
                "scan_completed": True,
                "created_asset_ids": ["new-local-id"],
            }

    monkeypatch.setattr("app.workers.tasks.SessionLocal", lambda: db)
    monkeypatch.setattr(
        "app.workers.tasks._get_user_immich_client",
        lambda *args: object(),
    )
    monkeypatch.setattr(
        "app.workers.tasks.AssetSyncService",
        FakeAssetSyncService,
    )
    monkeypatch.setattr(
        "app.workers.executor.enqueue_routing_classification",
        lambda *args, **kwargs: enqueued.append((args, kwargs)),
    )

    run_asset_sync(
        job.id,
        user_id=TEST_USER_ID,
        run_routing_after=True,
        quick_sync=True,
    )

    assert sync_kwargs["quick_sync"] is True
    assert sync_kwargs["created_after"] == "2026-10-08T17:55:00Z"
    assert sync_kwargs["created_before"] is not None
    assert enqueued[0][1]["asset_ids"] == ["new-local-id"]
    refreshed_cursor = db.query(AppSetting).filter(
        AppSetting.id == cursor_id
    ).one()
    assert refreshed_cursor.value > "2026-10-08T18:00:00Z"


def test_sync_cursor_never_moves_backwards(db):
    from datetime import datetime, timezone

    from app.models.app_setting import AppSetting
    from app.workers.tasks import _set_sync_cursor
    from tests.conftest import TEST_USER_ID

    _set_sync_cursor(
        db,
        TEST_USER_ID,
        "all",
        None,
        datetime(2026, 10, 8, 20, 0, tzinfo=timezone.utc),
    )
    _set_sync_cursor(
        db,
        TEST_USER_ID,
        "all",
        None,
        datetime(2026, 10, 8, 19, 0, tzinfo=timezone.utc),
    )

    cursor = db.query(AppSetting).filter(
        AppSetting.user_id == TEST_USER_ID,
        AppSetting.key == "quick_sync_cursor:all",
    ).one()
    assert cursor.value == "2026-10-08T20:00:00Z"


def test_resumed_quick_sync_routes_assets_created_before_pause(db, monkeypatch):
    from app.services.job_progress import JobProgressService
    from app.workers.tasks import run_asset_sync
    from tests.conftest import TEST_USER_ID

    job = JobProgressService(db).create_job(
        "asset_sync",
        params={
            "scope": "all",
            "run_routing_after": True,
            "quick_sync": True,
        },
        user_id=TEST_USER_ID,
    )
    job_id = job.id
    calls = 0
    enqueued = []

    class FakeAssetSyncService:
        def __init__(self, *args, **kwargs):
            pass

        def sync_all(self, **kwargs):
            nonlocal calls
            calls += 1
            if calls == 1:
                current = db.query(JobRun).filter(JobRun.id == job_id).one()
                current.status = "paused"
                db.commit()
                created_ids = ["created-before-pause"]
                completed = False
            else:
                created_ids = []
                completed = True
            return {
                "synced": len(created_ids),
                "created": len(created_ids),
                "updated": 0,
                "unchanged": 0,
                "errors": 0,
                "scan_completed": completed,
                "created_asset_ids": created_ids,
            }

    monkeypatch.setattr("app.workers.tasks.SessionLocal", lambda: db)
    monkeypatch.setattr(
        "app.workers.tasks._get_user_immich_client",
        lambda *args: object(),
    )
    monkeypatch.setattr(
        "app.workers.tasks.AssetSyncService",
        FakeAssetSyncService,
    )
    monkeypatch.setattr(
        "app.workers.executor.enqueue_routing_classification",
        lambda *args, **kwargs: enqueued.append((args, kwargs)),
    )

    run_asset_sync(
        job_id,
        user_id=TEST_USER_ID,
        run_routing_after=True,
        quick_sync=True,
    )
    paused = db.query(JobRun).filter(JobRun.id == job_id).one()
    assert paused.status == "paused"
    assert paused.params_json["created_asset_ids"] == ["created-before-pause"]
    assert enqueued == []

    paused.status = "queued"
    db.commit()
    run_asset_sync(
        job_id,
        user_id=TEST_USER_ID,
        run_routing_after=True,
        quick_sync=True,
    )

    assert enqueued[0][1]["asset_ids"] == ["created-before-pause"]


def test_run_asset_sync_does_not_enqueue_routing_when_paused(db, monkeypatch):
    from app.services.job_progress import JobProgressService
    from app.workers.tasks import run_asset_sync
    from tests.conftest import TEST_USER_ID

    job = JobProgressService(db).create_job(
        "asset_sync",
        params={"scope": "all", "run_routing_after": True},
        user_id=TEST_USER_ID,
    )
    enqueued = []

    class FakeAssetSyncService:
        def __init__(self, *args, **kwargs):
            pass

        def sync_all(self, **kwargs):
            job.status = "paused"
            db.commit()
            return {"synced": 0, "created": 0, "updated": 0, "errors": 0}

    monkeypatch.setattr("app.workers.tasks.SessionLocal", lambda: db)
    monkeypatch.setattr("app.workers.tasks._get_user_immich_client", lambda *args: object())
    monkeypatch.setattr("app.workers.tasks.AssetSyncService", FakeAssetSyncService)
    monkeypatch.setattr(
        "app.workers.executor.enqueue_routing_classification",
        lambda *args, **kwargs: enqueued.append((args, kwargs)),
    )

    job_id = job.id
    run_asset_sync(job_id, user_id=TEST_USER_ID, run_routing_after=True)

    refreshed = db.query(JobRun).filter(JobRun.id == job_id).first()
    assert refreshed.status == "paused"
    assert enqueued == []


def test_run_asset_sync_stop_check_preserves_pending_asset_updates(
    db,
    monkeypatch,
):
    from app.services.job_progress import JobProgressService
    from app.workers.tasks import run_asset_sync
    from tests.conftest import TEST_USER_ID

    job = JobProgressService(db).create_job(
        "asset_sync",
        params={"scope": "all", "full_sync": True},
        user_id=TEST_USER_ID,
    )
    asset = Asset(
        id="local-asset",
        user_id=TEST_USER_ID,
        immich_id="immich-asset",
        asset_type="IMAGE",
        people_json=None,
        faces_json=None,
    )
    db.add(asset)
    db.commit()
    asset_id = asset.id
    ControlSession = sessionmaker(
        autocommit=False,
        autoflush=False,
        bind=db.get_bind(),
    )
    session_calls = 0

    def session_factory():
        nonlocal session_calls
        session_calls += 1
        return db if session_calls == 1 else ControlSession()

    class FakeAssetSyncService:
        def __init__(self, *args, **kwargs):
            pass

        def sync_all(self, **kwargs):
            asset.people_json = [{"id": "person-1", "name": "Minh Ha"}]
            asset.faces_json = [{"id": "face-1", "person_name": "Minh Ha"}]

            assert kwargs["should_stop"]() is False
            assert asset in db.dirty
            assert asset.people_json[0]["name"] == "Minh Ha"

            db.commit()
            return {
                "synced": 1,
                "created": 0,
                "updated": 1,
                "unchanged": 0,
                "errors": 0,
            }

    monkeypatch.setattr("app.workers.tasks.SessionLocal", session_factory)
    monkeypatch.setattr(
        "app.workers.tasks._get_user_immich_client",
        lambda *args: object(),
    )
    monkeypatch.setattr(
        "app.workers.tasks.AssetSyncService",
        FakeAssetSyncService,
    )

    run_asset_sync(
        job.id,
        user_id=TEST_USER_ID,
        full_sync=True,
    )

    refreshed = db.query(Asset).filter(Asset.id == asset_id).one()
    assert refreshed.people_json[0]["name"] == "Minh Ha"
    assert refreshed.faces_json[0]["person_name"] == "Minh Ha"
    assert session_calls >= 2


# ---------------------------------------------------------------------------
# POST /api/routing/classify
# ---------------------------------------------------------------------------

def test_start_routing_classify_job(client):
    with patch("app.workers.executor.enqueue") as mock_enqueue:
        r = client.post("/api/routing/classify", json={})
    assert r.status_code == 200
    data = r.json()
    assert "job_id" in data
    assert "plan_id" in data
    assert data["status"] == "queued"
    mock_enqueue.assert_called_once()


def test_start_routing_classify_creates_db_record(client, db):
    with patch("app.workers.executor.enqueue"):
        r = client.post("/api/routing/classify", json={"limit": 10})
    job_id = r.json()["job_id"]
    job = db.query(JobRun).filter(JobRun.id == job_id).first()
    assert job is not None
    assert job.job_type == "routing_classification"


def test_start_routing_classify_persists_plan_id(client, db):
    with patch("app.workers.executor.enqueue"):
        r = client.post("/api/routing/classify", json={"limit": 10})
    job = db.query(JobRun).filter(JobRun.id == r.json()["job_id"]).first()
    assert job.params_json["plan_id"] == r.json()["plan_id"]


def test_start_routing_classify_persists_review_only(client, db):
    with patch("app.workers.executor.enqueue") as mock_enqueue:
        r = client.post(
            "/api/routing/classify",
            json={"asset_ids": ["asset-1"], "force": True, "review_only": True},
        )

    assert r.status_code == 200
    job = db.query(JobRun).filter(JobRun.id == r.json()["job_id"]).first()
    assert job.params_json["review_only"] is True
    assert mock_enqueue.call_args.args[-3] is True


def test_resume_routing_classification_uses_original_plan(db, monkeypatch):
    from app.routers.jobs import _resume_job_task
    from app.services.job_progress import JobProgressService
    from app.services.routing_plan_service import RoutingPlanService
    from tests.conftest import TEST_USER_ID

    job = JobProgressService(db).create_job(
        "routing_classification",
        params={"asset_ids": None, "limit": None, "force": False},
        user_id=TEST_USER_ID,
    )
    plan = RoutingPlanService(db, TEST_USER_ID).create_plan(job_id=job.id)
    plan_id = plan.id
    job.params_json = {"asset_ids": None, "limit": None, "force": False, "plan_id": plan_id}
    db.commit()
    captured = []

    monkeypatch.setattr("app.database.SessionLocal", lambda: db)
    monkeypatch.setattr(
        "app.workers.tasks.run_routing_classification",
        lambda *args: captured.append(args),
    )

    _resume_job_task(job.id)

    assert captured
    assert captured[0][0] == job.id
    assert captured[0][1] == plan_id


def test_resume_legacy_job_without_owner_fails(db, monkeypatch):
    from app.routers.jobs import _resume_job_task

    job = _make_legacy_job(db, job_type="routing_classification", status="queued")
    job_id = job.id

    class NonClosingSession:
        def __init__(self, wrapped):
            self._wrapped = wrapped

        def __getattr__(self, name):
            return getattr(self._wrapped, name)

        def close(self):
            pass

    monkeypatch.setattr("app.database.SessionLocal", lambda: NonClosingSession(db))

    _resume_job_task(job_id)

    refreshed = db.query(JobRun).filter(JobRun.id == job_id).first()
    assert refreshed.status == "failed"
    assert "missing an owner" in refreshed.message


# ---------------------------------------------------------------------------
# POST /api/jobs/{job_id}/cancel
# ---------------------------------------------------------------------------

def test_cancel_job(client, db):
    job = _make_job(db, status="queued")
    r = client.post(f"/api/jobs/{job.id}/cancel")
    assert r.status_code == 200
    assert r.json()["cancelled"] is True


def test_cancel_job_not_found(client):
    r = client.post("/api/jobs/nonexistent/cancel")
    assert r.status_code == 404


def test_cancel_legacy_unowned_job_not_found(client, db):
    job = _make_legacy_job(db)
    r = client.post(f"/api/jobs/{job.id}/cancel")
    assert r.status_code == 404


def test_cancel_completed_job_rejected(client, db):
    job = _make_job(db, status="completed")
    r = client.post(f"/api/jobs/{job.id}/cancel")
    assert r.status_code == 400


def test_cancel_failed_job_rejected(client, db):
    job = _make_job(db, status="failed")
    r = client.post(f"/api/jobs/{job.id}/cancel")
    assert r.status_code == 400


def test_cancel_already_cancelled_rejected(client, db):
    job = _make_job(db, status="cancelled")
    r = client.post(f"/api/jobs/{job.id}/cancel")
    assert r.status_code == 400


def _job_history(db, job, *, archived=False, review_only=False):
    asset = Asset(
        id=str(uuid.uuid4()), user_id=job.user_id, immich_id=str(uuid.uuid4()),
    )
    plan = RoutingPlan(
        id=str(uuid.uuid4()), user_id=job.user_id, job_id=job.id,
        status="ready", archived=archived, scope_json={"review_only": review_only},
    )
    prompt = PromptRun(
        id=str(uuid.uuid4()), asset_id=asset.id, job_run_id=job.id,
        provider_name="fake", status="success",
    )
    db.add_all([
        asset, plan, prompt,
        RoutingPlanItem(
            id=str(uuid.uuid4()), user_id=job.user_id, plan_id=plan.id,
            asset_id=asset.id, suggested_description="Keep until deletion",
        ),
        AuditLog(
            id=str(uuid.uuid4()), user_id=job.user_id, job_run_id=job.id,
            asset_id=asset.id, action="job-test",
        ),
    ])
    db.commit()
    return asset, plan, prompt


def test_delete_job_cleans_archived_history_and_preserves_asset_state(client, db):
    job = _make_job(db, status="completed")
    job_id = job.id
    asset, plan, _ = _job_history(db, job, archived=True)
    asset_id, plan_id = asset.id, plan.id
    unrelated = _make_job(db, status="completed")
    other_asset, other_plan, _ = _job_history(db, unrelated)
    db.add(AuditLog(
        id="independent-audit", user_id=TEST_USER_ID, asset_id=asset_id,
        action="unrelated",
    ))
    db.commit()

    response = client.delete(f"/api/jobs/{job_id}")

    assert response.status_code == 200
    db.expire_all()
    assert db.get(JobRun, job_id) is None
    assert db.get(RoutingPlan, plan_id) is None
    assert db.query(RoutingPlanItem).filter_by(plan_id=plan_id).count() == 0
    assert db.query(PromptRun).filter_by(job_run_id=job_id).count() == 0
    assert db.query(AuditLog).filter_by(job_run_id=job_id).count() == 0
    assert db.get(AuditLog, "independent-audit") is not None
    kept_asset = db.get(Asset, asset_id)
    assert kept_asset.routing_processed is True
    assert kept_asset.routing_last_status == "success"
    assert db.get(RoutingPlan, other_plan.id) is not None
    assert db.get(Asset, other_asset.id) is not None


def test_bulk_job_cleanup_preserves_active_and_other_users_jobs(client, db):
    finished = [_make_job(db, status=status) for status in ("completed", "failed", "cancelled")]
    ids = [job.id for job in finished]
    for job in finished:
        _job_history(db, job)
    active = _make_job(db, status="classifying_ai")
    other = JobRun(
        id="other-user-job", user_id=TEST_ADMIN_ID, job_type="routing_classification",
        status="completed",
    )
    db.add(other)
    db.commit()
    _, other_plan, _ = _job_history(db, other)

    assert client.delete("/api/jobs").json() == {"deleted": 3}
    db.expire_all()
    assert db.query(JobRun).filter(JobRun.id.in_(ids)).count() == 0
    assert db.get(JobRun, active.id) is not None
    assert db.get(RoutingPlan, other_plan.id) is not None
    assert client.delete("/api/jobs/other-user-job").status_code == 404


def test_job_cleanup_waits_for_cancelled_worker(client, db):
    job = _make_job(db, status="cancelled")
    job.worker_active = True
    db.commit()
    _, plan, _ = _job_history(db, job)
    assert client.delete(f"/api/jobs/{job.id}").status_code == 409
    assert client.delete("/api/jobs").status_code == 409
    assert db.get(RoutingPlan, plan.id) is not None
    job.worker_active = False
    db.commit()
    assert client.delete(f"/api/jobs/{job.id}").status_code == 200


def test_job_cleanup_rolls_back_all_history_on_failure(db):
    from app.services.job_progress import JobProgressService

    job = _make_job(db, status="completed")
    job_id = job.id
    asset, plan, prompt = _job_history(db, job)
    asset_id, plan_id, prompt_id = asset.id, plan.id, prompt.id
    with patch.object(db, "commit", side_effect=RuntimeError("commit failed")):
        with pytest.raises(RuntimeError, match="commit failed"):
            JobProgressService(db).delete_job(job_id, TEST_USER_ID)
    db.expire_all()
    assert db.get(JobRun, job_id) is not None
    assert db.get(RoutingPlan, plan_id) is not None
    assert db.get(PromptRun, prompt_id) is not None
    assert db.get(Asset, asset_id).routing_processed is False


def test_deleting_latest_attempt_keeps_status_newer_than_remaining_history(db):
    from datetime import datetime
    from app.services.job_progress import JobProgressService
    from app.services.routing_state import latest_routing_status

    old = _make_job(db, status="failed")
    new = _make_job(db, status="completed")
    asset, _, prompt = _job_history(db, new, review_only=True)
    asset_id, new_id = asset.id, new.id
    prompt.created_at = datetime(2026, 1, 2)
    db.add(PromptRun(
        id="older-failure", asset_id=asset_id, job_run_id=old.id,
        provider_name="fake", status="failed", created_at=datetime(2026, 1, 1),
    ))
    db.commit()

    JobProgressService(db).delete_job(new_id, TEST_USER_ID)
    assert db.query(latest_routing_status()).select_from(Asset).filter(
        Asset.id == asset_id,
    ).scalar() == "success"
    db.expire_all()
    assert db.get(Asset, asset_id).routing_processed is False


def test_deleted_or_cancelled_job_cannot_start(db):
    from app.services.job_progress import JobProgressService, JobStoppedError

    job = _make_job(db, status="cancelled")
    with pytest.raises(JobStoppedError):
        JobProgressService(db).start_job(job.id)
    with pytest.raises(JobStoppedError):
        JobProgressService(db).start_job("deleted-job")
