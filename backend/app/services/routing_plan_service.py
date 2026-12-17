"""
RoutingPlanService — manage routing plans and their items.
"""
from __future__ import annotations
import uuid
from datetime import datetime
from typing import List, Optional, Dict, Any, Iterator

from sqlalchemy import func
from sqlalchemy.orm import Session, load_only

from ..config import settings
from ..models.routing_plan import RoutingPlan, RoutingPlanItem
from ..models.bucket import Bucket
from .routing_decision import RoutingDecision
from .routing_state import preserve_routing_state


class RoutingPlanService:
    def __init__(self, db: Session, user_id: str):
        self.db = db
        self.user_id = user_id

    # ------------------------------------------------------------------
    # CRUD
    # ------------------------------------------------------------------

    def create_plan(
        self,
        job_id: Optional[str] = None,
        scope: Optional[Dict[str, Any]] = None,
        status: str = "draft",
    ) -> RoutingPlan:
        plan = RoutingPlan(
            id=str(uuid.uuid4()),
            user_id=self.user_id,
            job_id=job_id,
            status=status,
            scope_json=scope or {},
            summary_json={},
        )
        self.db.add(plan)
        self.db.commit()
        self.db.refresh(plan)
        return plan

    def get_plan(self, plan_id: str) -> Optional[RoutingPlan]:
        return (
            self.db.query(RoutingPlan)
            .filter(RoutingPlan.id == plan_id, RoutingPlan.user_id == self.user_id)
            .first()
        )

    def list_plans(
        self,
        status: Optional[str] = None,
        archived: bool = False,
        limit: int = 10,
        offset: int = 0,
    ) -> tuple[List[RoutingPlan], bool]:
        q = (
            self.db.query(RoutingPlan)
            .options(load_only(
                RoutingPlan.id,
                RoutingPlan.status,
                RoutingPlan.scope_json,
                RoutingPlan.archived,
                RoutingPlan.created_at,
                RoutingPlan.updated_at,
            ))
            .filter(RoutingPlan.user_id == self.user_id)
        )
        if status:
            q = q.filter(RoutingPlan.status == status)
        q = q.filter(RoutingPlan.archived.is_(archived))
        q = q.filter(
            func.coalesce(
                RoutingPlan.scope_json["review_only"].as_boolean(),
                False,
            ).is_(False)
        )
        plans = (
            q.order_by(RoutingPlan.created_at.desc(), RoutingPlan.id.desc())
            .offset(offset)
            .limit(limit + 1)
            .all()
        )
        return plans[:limit], len(plans) > limit

    def set_archived(self, plan_id: str, archived: bool) -> Optional[RoutingPlan]:
        plan = self.get_plan(plan_id)
        if not plan:
            return None
        plan.archived = archived
        plan.updated_at = datetime.utcnow()
        self.db.commit()
        self.db.refresh(plan)
        return plan

    def delete_plan(self, plan_id: str) -> bool:
        plan = self.get_plan(plan_id)
        if not plan:
            return False
        (
            self.db.query(RoutingPlanItem)
            .filter(
                RoutingPlanItem.plan_id == plan_id,
                RoutingPlanItem.user_id == self.user_id,
            )
            .delete(synchronize_session=False)
        )
        self.db.delete(plan)
        self.db.commit()
        return True

    def item_counts_by_plan(self, plan_ids: List[str]) -> Dict[str, int]:
        if not plan_ids:
            return {}
        rows = (
            self.db.query(RoutingPlanItem.plan_id, func.count(RoutingPlanItem.id))
            .filter(
                RoutingPlanItem.user_id == self.user_id,
                RoutingPlanItem.plan_id.in_(plan_ids),
            )
            .group_by(RoutingPlanItem.plan_id)
            .all()
        )
        return {plan_id: count for plan_id, count in rows}

    def add_item(
        self,
        plan: RoutingPlan,
        asset_id: str,
        decision: RoutingDecision,
        ai_metadata: Dict[str, Any],
    ) -> RoutingPlanItem:
        primary = decision.primary

        status = "approved" if decision.auto_apply else "pending"

        item = RoutingPlanItem(
            id=str(uuid.uuid4()),
            user_id=self.user_id,
            plan_id=plan.id,
            asset_id=asset_id,
            primary_bucket_id=primary.bucket_id if primary else None,
            primary_bucket_path=primary.path if primary else None,
            secondary_bucket_ids_json=[c.bucket_id for c in decision.secondary],
            disposition=decision.disposition,
            confidence=primary.confidence if primary else None,
            review_required=decision.review_required,
            auto_apply=decision.auto_apply,
            review_reasons_json=list(decision.review_reasons),
            reason_codes_json=list(decision.reason_codes),
            safety_flags_json=dict(decision.safety_flags),
            quality_flags_json=dict(decision.quality_flags),
            suggested_description=ai_metadata.get("description"),
            suggested_tags_json=list(ai_metadata.get("tags") or []),
            suggested_location_json=ai_metadata.get("location"),
            suggested_caption=ai_metadata.get("caption"),
            status=status,
        )
        self.db.add(item)
        self.db.flush()
        preserve_routing_state(self.db, self.user_id, [asset_id])
        self.db.commit()
        self.db.refresh(item)
        return item

    def list_items(
        self,
        plan_id: str,
        status: Optional[str] = None,
        bucket_id: Optional[str] = None,
    ) -> List[RoutingPlanItem]:
        q = self.db.query(RoutingPlanItem).filter(
            RoutingPlanItem.plan_id == plan_id,
        )
        if status:
            q = q.filter(RoutingPlanItem.status == status)
        if bucket_id:
            q = q.filter(RoutingPlanItem.primary_bucket_id == bucket_id)
        return q.all()

    def list_group_items(
        self,
        plan_id: str,
        group_key: str,
        page: int = 1,
        page_size: int = settings.ROUTING_PLAN_PAGE_SIZE,
        bucket_id: Optional[str] = None,
        path: Optional[str] = None,
    ) -> List[RoutingPlanItem]:
        terminal_groups = ("applied", "failed", "rejected")
        query = self.db.query(RoutingPlanItem).filter(
            RoutingPlanItem.plan_id == plan_id,
        )
        if group_key == "auto_applied":
            query = query.filter(RoutingPlanItem.status == "applied")
        elif group_key == "failed":
            query = query.filter(RoutingPlanItem.status == "failed")
        elif group_key == "rejected":
            query = query.filter(RoutingPlanItem.status == "rejected")
        elif group_key == "trash_candidates":
            query = query.filter(
                RoutingPlanItem.status.notin_(terminal_groups),
                RoutingPlanItem.disposition == "trash_candidate",
            )
        elif group_key == "needs_review":
            query = query.filter(
                RoutingPlanItem.status.notin_(terminal_groups),
                RoutingPlanItem.disposition != "trash_candidate",
                RoutingPlanItem.review_required.is_(True),
            )
        elif group_key == "ready_to_approve":
            query = query.filter(
                RoutingPlanItem.status.notin_(terminal_groups),
                RoutingPlanItem.disposition != "trash_candidate",
                RoutingPlanItem.review_required.is_(False),
            )
        else:
            return []

        if bucket_id is not None:
            query = query.filter(
                RoutingPlanItem.primary_bucket_id == bucket_id,
            )
        elif path is None:
            query = query.filter(
                RoutingPlanItem.primary_bucket_path.is_(None),
            )
        else:
            query = query.filter(
                RoutingPlanItem.primary_bucket_path == path,
            )

        return (
            query.order_by(RoutingPlanItem.created_at.asc())
            .offset((page - 1) * page_size)
            .limit(page_size)
            .all()
        )

    def get_item(self, item_id: str) -> Optional[RoutingPlanItem]:
        return (
            self.db.query(RoutingPlanItem)
            .filter(
                RoutingPlanItem.id == item_id,
                RoutingPlanItem.user_id == self.user_id,
            )
            .first()
        )

    def iter_items(self, plan_id: str) -> Iterator[RoutingPlanItem]:
        last_id = None
        while True:
            query = self.db.query(RoutingPlanItem).filter(
                RoutingPlanItem.plan_id == plan_id,
                RoutingPlanItem.user_id == self.user_id,
            )
            if last_id is not None:
                query = query.filter(RoutingPlanItem.id > last_id)
            batch = query.order_by(RoutingPlanItem.id).limit(100).all()
            if not batch:
                return
            last_id = batch[-1].id
            yield from batch
            del batch

    # ------------------------------------------------------------------
    # Summary
    # ------------------------------------------------------------------

    def summarize(self, plan_id: str) -> Dict[str, Any]:
        items = (
            self.db.query(RoutingPlanItem)
            .options(load_only(
                RoutingPlanItem.id,
                RoutingPlanItem.primary_bucket_id,
                RoutingPlanItem.primary_bucket_path,
                RoutingPlanItem.disposition,
                RoutingPlanItem.review_required,
                RoutingPlanItem.status,
            ))
            .filter(
                RoutingPlanItem.plan_id == plan_id,
            )
            .all()
        )
        groups: Dict[str, Dict[str, Any]] = {
            "auto_applied": {},
            "ready_to_approve": {},
            "needs_review": {},
            "trash_candidates": {},
            "rejected": {},
            "failed": {},
        }
        for item in items:
            group = self._classify_group(item)
            path = item.primary_bucket_path or "(no destination)"
            bucket = groups[group].setdefault(
                path,
                {
                    "path": path,
                    "bucket_id": item.primary_bucket_id,
                    "count": 0,
                    "item_ids": [],
                },
            )
            bucket["count"] += 1
            bucket["item_ids"].append(item.id)

        total = len(items)
        return {
            "plan_id": plan_id,
            "total": total,
            "page_size": settings.ROUTING_PLAN_PAGE_SIZE,
            "writeback": self._writeback_summary(items),
            "groups": {
                k: list(v.values()) for k, v in groups.items()
            },
        }

    def _writeback_summary(
        self,
        items: List[RoutingPlanItem],
    ) -> Dict[str, int]:
        bucket_ids = {
            item.primary_bucket_id
            for item in items
            if item.primary_bucket_id
        }
        buckets = {}
        if bucket_ids:
            buckets = {
                bucket.id: bucket
                for bucket in self.db.query(Bucket).filter(
                    Bucket.user_id == self.user_id,
                    Bucket.id.in_(bucket_ids),
                ).all()
            }

        summary = {
            "write_description": 0,
            "write_tags": 0,
            "move_to_album": 0,
            "move_to_trash": 0,
        }
        for item in items:
            if item.status in ("rejected", "failed"):
                continue
            bucket = buckets.get(item.primary_bucket_id)
            if not bucket:
                continue
            if bucket.write_description:
                summary["write_description"] += 1
            if bucket.write_tags:
                summary["write_tags"] += 1
            if bucket.destination_type == "immich_album":
                summary["move_to_album"] += 1
            elif bucket.destination_type == "immich_trash":
                summary["move_to_trash"] += 1
        return summary

    def _classify_group(self, item: RoutingPlanItem) -> str:
        if item.status == "applied":
            return "auto_applied"
        if item.status == "failed":
            return "failed"
        if item.status == "rejected":
            return "rejected"
        if item.disposition == "trash_candidate":
            return "trash_candidates"
        if item.review_required:
            return "needs_review"
        return "ready_to_approve"

    # ------------------------------------------------------------------
    # Item actions
    # ------------------------------------------------------------------

    def approve_items(self, item_ids: List[str], plan_id: Optional[str] = None) -> int:
        items = self.list_items_by_ids(item_ids, plan_id=plan_id)
        count = 0
        for item in items:
            if item.status in ("pending", "failed"):
                item.status = "approved"
                item.error_message = None
                count += 1
        self.db.commit()
        return count

    def reject_items(self, item_ids: List[str], plan_id: Optional[str] = None) -> int:
        items = self.list_items_by_ids(item_ids, plan_id=plan_id)
        count = 0
        for item in items:
            if item.status in ("pending", "failed"):
                item.status = "rejected"
                item.error_message = None
                count += 1
        self.db.commit()
        return count

    def update_item(
        self,
        plan_id: str,
        item_id: str,
        updates: Dict[str, Any],
    ) -> RoutingPlanItem:
        item = (
            self.db.query(RoutingPlanItem)
            .filter(
                RoutingPlanItem.user_id == self.user_id,
                RoutingPlanItem.plan_id == plan_id,
                RoutingPlanItem.id == item_id,
            )
            .first()
        )
        if not item:
            raise ValueError("Routing plan item not found")
        if item.status not in ("pending", "failed"):
            raise ValueError("Only pending or failed routing plan items can be edited")

        if "primary_bucket_id" in updates:
            bucket_id = updates.pop("primary_bucket_id")
            if bucket_id is None:
                item.primary_bucket_id = None
                item.primary_bucket_path = None
                item.disposition = "review"
            else:
                target = self.db.query(Bucket).filter(
                    Bucket.id == bucket_id,
                    Bucket.user_id == self.user_id,
                    Bucket.is_leaf.is_(True),
                    Bucket.enabled.is_(True),
                ).first()
                if not target:
                    raise ValueError(
                        "Target routing destination not found or unavailable"
                    )
                item.primary_bucket_id = target.id
                item.primary_bucket_path = target.path or target.name
                item.disposition = (
                    "trash_candidate"
                    if target.destination_type == "immich_trash"
                    else "keep"
                )

        column_names = {
            "suggested_description": "suggested_description",
            "suggested_tags": "suggested_tags_json",
            "suggested_location": "suggested_location_json",
            "suggested_caption": "suggested_caption",
        }
        for field, column_name in column_names.items():
            if field in updates:
                setattr(item, column_name, updates[field])

        self.db.commit()
        self.db.refresh(item)
        return item

    def move_items(
        self,
        item_ids: List[str],
        target_bucket_id: str,
        plan_id: Optional[str] = None,
    ) -> int:
        target = (
            self.db.query(Bucket)
            .filter(Bucket.id == target_bucket_id, Bucket.user_id == self.user_id)
            .first()
        )
        if not target:
            raise ValueError(f"Target bucket {target_bucket_id} not found")
        items = self.list_items_by_ids(item_ids, plan_id=plan_id)
        count = 0
        from .routing_learning import RoutingLearningService
        learner = RoutingLearningService(self.db, self.user_id)
        for item in items:
            from_bucket = item.primary_bucket_id
            item.primary_bucket_id = target.id
            item.primary_bucket_path = target.path or target.name
            if target.destination_type == "immich_trash":
                item.disposition = "trash_candidate"
            elif item.disposition == "trash_candidate":
                item.disposition = "review"
            count += 1
            try:
                learner.record_correction(item.asset_id, from_bucket, target.id)
            except Exception:
                # Learning is best-effort; never block the move.
                pass
        self.db.commit()
        return count

    def update_status(self, item_id: str, status: str, error: Optional[str] = None) -> None:
        item = self.get_item(item_id)
        if not item:
            return
        item.status = status
        if error is not None:
            item.error_message = error
        self.db.commit()

    def list_items_by_ids(
        self,
        item_ids: List[str],
        plan_id: Optional[str] = None,
    ) -> List[RoutingPlanItem]:
        if not item_ids:
            return []
        query = self.db.query(RoutingPlanItem).filter(
            RoutingPlanItem.user_id == self.user_id,
            RoutingPlanItem.id.in_(item_ids),
        )
        if plan_id is not None:
            query = query.filter(RoutingPlanItem.plan_id == plan_id)
        return query.all()

    def mark_plan_applied(self, plan_id: str) -> None:
        plan = self.get_plan(plan_id)
        if not plan:
            return
        statuses = dict(self.db.query(
            RoutingPlanItem.status, func.count(RoutingPlanItem.id),
        ).filter(
            RoutingPlanItem.plan_id == plan_id,
            RoutingPlanItem.user_id == self.user_id,
        ).group_by(RoutingPlanItem.status).all())
        any_pending = statuses.get("pending", 0) + statuses.get("approved", 0) > 0
        any_applied = statuses.get("applied", 0) > 0
        if any_pending:
            plan.status = "partially_applied"
        elif any_applied:
            plan.status = "applied"
        plan.updated_at = datetime.utcnow()
        self.db.commit()
