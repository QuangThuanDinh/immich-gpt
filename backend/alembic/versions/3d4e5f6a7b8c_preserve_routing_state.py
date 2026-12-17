"""Preserve processing state independently of deletable job history."""
from alembic import op
import sqlalchemy as sa

revision = "3d4e5f6a7b8c"
down_revision = "2c3d4e5f6a7b"
branch_labels = None
depends_on = None


def upgrade() -> None:
    connection = op.get_bind()
    columns = {column["name"] for column in sa.inspect(connection).get_columns("assets")}
    for column in (
        sa.Column("routing_processed", sa.Boolean(), nullable=False, server_default=sa.false()),
        sa.Column("routing_last_status", sa.String(), nullable=True),
        sa.Column("routing_last_prompt_at", sa.DateTime(), nullable=True),
        sa.Column("routing_last_prompt_id", sa.String(), nullable=True),
    ):
        if column.name not in columns:
            op.add_column("assets", column)
    if "worker_active" not in {
        column["name"] for column in sa.inspect(connection).get_columns("job_runs")
    }:
        op.add_column("job_runs", sa.Column(
            "worker_active", sa.Boolean(), nullable=False, server_default=sa.false(),
        ))
    if "ix_prompt_runs_latest_status" not in {
        index["name"] for index in sa.inspect(connection).get_indexes("prompt_runs")
    }:
        op.create_index(
            "ix_prompt_runs_latest_status", "prompt_runs",
            ["asset_id", "created_at", "id", "status"],
        )
    if "ix_routing_plan_items_owner_asset" not in {
        index["name"] for index in sa.inspect(connection).get_indexes("routing_plan_items")
    }:
        op.create_index(
            "ix_routing_plan_items_owner_asset", "routing_plan_items",
            ["user_id", "asset_id", "plan_id"],
        )
    assets = sa.table(
        "assets", sa.column("id"), sa.column("user_id"), sa.column("routing_processed"),
        sa.column("routing_last_status"), sa.column("routing_last_prompt_at"),
        sa.column("routing_last_prompt_id"),
    )
    prompts = sa.table(
        "prompt_runs", sa.column("id"), sa.column("asset_id"),
        sa.column("status"), sa.column("created_at"),
    )
    plans = sa.table(
        "routing_plans", sa.column("id"), sa.column("user_id"),
        sa.column("scope_json", sa.JSON()),
    )
    items = sa.table(
        "routing_plan_items", sa.column("id"), sa.column("asset_id"),
        sa.column("plan_id"), sa.column("user_id"),
    )

    def latest(column):
        return (
            sa.select(column).where(prompts.c.asset_id == assets.c.id)
            .order_by(prompts.c.created_at.desc(), prompts.c.id.desc())
            .limit(1).correlate(assets).scalar_subquery()
        )

    review_only = plans.c.scope_json["review_only"].as_boolean()
    routed = (
        sa.select(items.c.id).join(plans, plans.c.id == items.c.plan_id)
        .where(
            items.c.asset_id == assets.c.id,
            items.c.user_id == assets.c.user_id,
            plans.c.user_id == assets.c.user_id,
            sa.or_(review_only.is_(None), review_only.is_(False)),
        ).correlate(assets).exists()
    )
    op.execute(assets.update().values(
        routing_processed=routed,
        routing_last_status=latest(prompts.c.status),
        routing_last_prompt_at=latest(prompts.c.created_at),
        routing_last_prompt_id=latest(prompts.c.id),
    ))


def downgrade() -> None:
    op.drop_index("ix_routing_plan_items_owner_asset", table_name="routing_plan_items")
    op.drop_index("ix_prompt_runs_latest_status", table_name="prompt_runs")
    op.drop_column("job_runs", "worker_active")
    for name in (
        "routing_last_prompt_id", "routing_last_prompt_at",
        "routing_last_status", "routing_processed",
    ):
        op.drop_column("assets", name)
