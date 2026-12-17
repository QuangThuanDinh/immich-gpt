from typing import Optional, List

from sqlalchemy import and_, case, or_, select, update
from sqlalchemy.orm import Session

from ..models.asset import Asset
from ..models.prompt_run import PromptRun
from ..models.routing_plan import RoutingPlan, RoutingPlanItem


def _latest_prompt(column):
    return (
        select(column)
        .where(PromptRun.asset_id == Asset.id)
        .order_by(PromptRun.created_at.desc(), PromptRun.id.desc())
        .limit(1)
        .correlate(Asset)
        .scalar_subquery()
    )


def _prompt_is_current():
    timestamp = _latest_prompt(PromptRun.created_at)
    prompt_id = _latest_prompt(PromptRun.id)
    return and_(
        prompt_id.is_not(None),
        or_(
            Asset.routing_last_prompt_at.is_(None),
            timestamp > Asset.routing_last_prompt_at,
            and_(
                timestamp == Asset.routing_last_prompt_at,
                prompt_id >= Asset.routing_last_prompt_id,
            ),
        ),
    )


def latest_routing_status():
    return case(
        (_prompt_is_current(), _latest_prompt(PromptRun.status)),
        else_=Asset.routing_last_status,
    )


def has_routing_history():
    review_only = RoutingPlan.scope_json["review_only"].as_boolean()
    return (
        select(RoutingPlanItem.id)
        .join(RoutingPlan, RoutingPlan.id == RoutingPlanItem.plan_id)
        .where(
            RoutingPlanItem.asset_id == Asset.id,
            RoutingPlanItem.user_id == Asset.user_id,
            RoutingPlan.user_id == Asset.user_id,
            or_(review_only.is_(None), review_only.is_(False)),
        )
        .correlate(Asset)
        .exists()
    )


def preserve_routing_state(
    db: Session, user_id: str, asset_ids: Optional[List[str]] = None,
) -> None:
    current = _prompt_is_current()
    statement = update(Asset).where(Asset.user_id == user_id)
    if asset_ids is not None:
        statement = statement.where(Asset.id.in_(asset_ids))
    db.execute(
        statement.values(
            routing_processed=or_(Asset.routing_processed, has_routing_history()),
            routing_last_status=latest_routing_status(),
            routing_last_prompt_at=case(
                (current, _latest_prompt(PromptRun.created_at)),
                else_=Asset.routing_last_prompt_at,
            ),
            routing_last_prompt_id=case(
                (current, _latest_prompt(PromptRun.id)),
                else_=Asset.routing_last_prompt_id,
            ),
        ),
        execution_options={"synchronize_session": False},
    )
