"""
JobProgressService: manages job state, progress updates, and log lines.
"""
import uuid
from contextlib import contextmanager
from datetime import datetime, timezone
from typing import Iterator, Optional, List
from zoneinfo import ZoneInfo

from ..config import settings

def _now() -> datetime:
    return datetime.now(timezone.utc).replace(tzinfo=None)


def _log_timestamp() -> str:
    return datetime.now(ZoneInfo(settings.TZ)).strftime("%H:%M:%S")


from sqlalchemy.orm import Session
from sqlalchemy import or_
from ..models.job_run import JobRun

TERMINAL_JOB_STATUSES = frozenset({"completed", "failed", "cancelled"})


class JobStoppedError(ValueError):
    pass


class JobProgressService:
    def __init__(self, db: Session):
        self.db = db
        self._defer_depth = 0
        self._dirty_job_ids: set[str] = set()

    @contextmanager
    def defer_commits(self) -> Iterator[None]:
        """Batch progress writes within a worker scope.

        Status reads and external API calls can produce many progress ticks.
        Deferring those commits lets long-running jobs persist a coherent final
        state without taking a SQLite write lock for every log line.
        """
        self._defer_depth += 1
        try:
            yield
            self.flush()
        except Exception:
            self.db.rollback()
            self._dirty_job_ids.clear()
            raise
        finally:
            self._defer_depth -= 1

    def flush(self) -> None:
        if not self._dirty_job_ids:
            return
        self.db.commit()
        self._dirty_job_ids.clear()

    def create_job(
        self,
        job_type: str,
        params: Optional[dict] = None,
        user_id: Optional[str] = None,
    ) -> JobRun:
        job = JobRun(
            id=str(uuid.uuid4()),
            user_id=user_id,
            job_type=job_type,
            status="queued",
            progress_percent=0.0,
            processed_count=0,
            total_count=0,
            success_count=0,
            error_count=0,
            params_json=params or {},
            log_lines_json=[],
        )
        self.db.add(job)
        self.db.commit()
        self.db.refresh(job)
        return job

    def start_job(self, job_id: str, total_count: int = 0) -> None:
        claimed = self.db.query(JobRun).filter(
            JobRun.id == job_id,
            JobRun.status != "cancelled",
        ).update({
            JobRun.status: "starting",
            JobRun.total_count: total_count,
            JobRun.started_at: _now(),
            JobRun.worker_active: True,
        }, synchronize_session="fetch")
        if not claimed:
            self.db.rollback()
            raise JobStoppedError(f"Job {job_id} was cancelled or deleted before execution")
        self.db.commit()

    def update_progress(
        self,
        job_id: str,
        status: Optional[str] = None,
        current_step: Optional[str] = None,
        processed: Optional[int] = None,
        total: Optional[int] = None,
        success_delta: int = 0,
        error_delta: int = 0,
        message: Optional[str] = None,
        log_line: Optional[str] = None,
        flush: bool = False,
    ) -> None:
        job = self._get(job_id)
        if status:
            job.status = status
        if current_step:
            job.current_step = current_step
        if processed is not None:
            job.processed_count = processed
        if total is not None:
            job.total_count = total
        job.success_count += success_delta
        job.error_count += error_delta
        if message:
            job.message = message
        if job.total_count > 0:
            job.progress_percent = round(
                (job.processed_count / job.total_count) * 100, 1
            )
        if log_line:
            lines = list(job.log_lines_json or [])
            ts = _log_timestamp()
            lines.append(f"[{ts}] {log_line}")
            # Keep last 500 lines
            job.log_lines_json = lines[-500:]
        job.updated_at = _now()
        if flush:
            self._dirty_job_ids.add(job_id)
            self.flush()
        else:
            self._commit_or_defer(job_id)

    def complete_job(self, job_id: str, message: Optional[str] = None) -> None:
        self.flush()
        job = self._get(job_id)
        job.status = "completed"
        job.progress_percent = 100.0
        job.completed_at = _now()
        job.updated_at = _now()
        if message:
            job.message = message
        self.db.commit()

    def fail_job(self, job_id: str, message: str) -> None:
        self.flush()
        job = self._get(job_id)
        job.status = "failed"
        job.message = message
        job.completed_at = _now()
        job.updated_at = _now()
        self.db.commit()

    def reset_for_retry(self, job_id: str) -> None:
        self.flush()
        """Reset a failed job back to queued so it can be re-enqueued by RQ retry."""
        job = self._get(job_id)
        job.status = "queued"
        job.progress_percent = 0.0
        job.processed_count = 0
        job.success_count = 0
        job.error_count = 0
        job.message = None
        job.started_at = None
        job.completed_at = None
        job.current_step = None
        # Preserve log history — append a separator line
        lines = list(job.log_lines_json or [])
        lines.append(f"[{_log_timestamp()}] --- retrying ---")
        job.log_lines_json = lines[-500:]
        self.db.commit()

    def cancel_job(self, job_id: str) -> None:
        self.flush()
        job = self._get(job_id)
        job.status = "cancelled"
        job.completed_at = _now()
        job.updated_at = _now()
        self.db.commit()

    def pause_job(self, job_id: str) -> None:
        self.flush()
        job = self._get(job_id)
        job.status = "paused"
        job.updated_at = _now()
        self.db.commit()

    def resume_job(self, job_id: str) -> None:
        self.flush()
        job = self._get(job_id)
        job.status = "queued"
        job.updated_at = _now()
        self.db.commit()

    def delete_job(self, job_id: str, user_id: Optional[str] = None) -> None:
        job = self._get(job_id)
        if user_id is not None and job.user_id != user_id:
            raise ValueError("Job not found")
        if job.status not in TERMINAL_JOB_STATUSES:
            raise ValueError("Can only delete completed, failed, or cancelled jobs")
        if not job.user_id:
            raise ValueError("Job is missing an owner")
        self.delete_jobs(job.user_id, [job_id])

    def delete_jobs(self, user_id: str, job_ids: Optional[List[str]] = None) -> int:
        from ..models.prompt_run import PromptRun
        from ..models.audit_log import AuditLog
        from ..models.routing_plan import RoutingPlan, RoutingPlanItem
        from .routing_state import preserve_routing_state

        try:
            query = self.db.query(JobRun).filter(
                JobRun.user_id == user_id,
                JobRun.status.in_(TERMINAL_JOB_STATUSES),
            )
            if job_ids is not None:
                query = query.filter(JobRun.id.in_(job_ids))
            # Take the SQLite write lock before checking worker activity.
            query.update({JobRun.status: JobRun.status}, synchronize_session=False)
            if query.filter(JobRun.worker_active.is_(True)).count():
                raise ValueError("A finished job still has an active worker; wait for it to stop")
            ids = [job_id for (job_id,) in query.with_entities(JobRun.id).all()]
            if job_ids is not None and set(ids) != set(job_ids):
                raise ValueError("Job state changed before deletion; wait for execution to stop")
            if not ids:
                self.db.commit()
                return 0
            preserve_routing_state(self.db, user_id)
            for start in range(0, len(ids), 100):
                batch_ids = ids[start:start + 100]
                plans = self.db.query(RoutingPlan.id).filter(
                    RoutingPlan.user_id == user_id,
                    RoutingPlan.job_id.in_(batch_ids),
                )
                self.db.query(RoutingPlanItem).filter(
                    RoutingPlanItem.user_id == user_id,
                    RoutingPlanItem.plan_id.in_(plans),
                ).delete(synchronize_session=False)
                self.db.query(RoutingPlan).filter(
                    RoutingPlan.user_id == user_id,
                    RoutingPlan.job_id.in_(batch_ids),
                ).delete(synchronize_session=False)
                self.db.query(PromptRun).filter(
                    PromptRun.job_run_id.in_(batch_ids),
                ).delete(synchronize_session=False)
                self.db.query(AuditLog).filter(
                    AuditLog.user_id == user_id,
                    AuditLog.job_run_id.in_(batch_ids),
                ).delete(synchronize_session=False)
                self.db.query(JobRun).filter(
                    JobRun.user_id == user_id,
                    JobRun.id.in_(batch_ids),
                ).delete(synchronize_session=False)
            self.db.commit()
            self._dirty_job_ids.difference_update(ids)
            return len(ids)
        except Exception:
            self.db.rollback()
            raise

    def get_job(self, job_id: str) -> Optional[JobRun]:
        return self.db.query(JobRun).filter(JobRun.id == job_id).first()

    def list_jobs(
        self,
        job_type: Optional[str] = None,
        status: Optional[str] = None,
        limit: int = 20,
        user_id: Optional[str] = None,
    ) -> List[JobRun]:
        q = self.db.query(JobRun)
        if user_id:
            q = q.filter(JobRun.user_id == user_id)
        if job_type:
            q = q.filter(JobRun.job_type == job_type)
        if status:
            q = q.filter(JobRun.status == status)
        review_only = JobRun.params_json["review_only"].as_boolean()
        q = q.filter(or_(review_only.is_(None), review_only.is_(False)))
        return q.order_by(JobRun.created_at.desc()).limit(limit).all()

    def _get(self, job_id: str) -> JobRun:
        job = self.db.query(JobRun).filter(JobRun.id == job_id).first()
        if not job:
            raise ValueError(f"Job {job_id} not found")
        return job

    def _commit_or_defer(self, job_id: str) -> None:
        if self._defer_depth:
            self._dirty_job_ids.add(job_id)
        else:
            self.db.commit()
