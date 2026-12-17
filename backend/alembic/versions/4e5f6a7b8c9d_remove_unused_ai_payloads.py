"""Permanently remove unused AI payloads and compact SQLite once."""
import logging

from alembic import op
import sqlalchemy as sa

revision = "4e5f6a7b8c9d"
down_revision = "3d4e5f6a7b8c"
branch_labels = None
depends_on = None

logger = logging.getLogger("alembic.runtime.migration")


def upgrade() -> None:
    connection = op.get_bind()
    for table, column in (
        ("prompt_runs", "assembled_prompt_json"),
        ("routing_plan_items", "raw_ai_response_json"),
    ):
        columns = {item["name"] for item in sa.inspect(connection).get_columns(table)}
        if column in columns:
            logger.info("Removing unused AI payload %s.%s", table, column)
            if connection.dialect.name == "sqlite" and connection.dialect.server_version_info < (3, 35):
                with op.batch_alter_table(table) as batch:
                    batch.drop_column(column)
            else:
                op.drop_column(table, column)
    if connection.dialect.name == "sqlite":
        logger.info("Compacting SQLite; startup waits for completion. Temporary disk space is required.")
        with op.get_context().autocommit_block():
            op.execute("VACUUM")
            checkpoint = connection.execute(sa.text("PRAGMA wal_checkpoint(TRUNCATE)")).one()
            if checkpoint[0]:
                raise RuntimeError("SQLite checkpoint is busy; stop other database users before retrying startup")
        logger.info("Unused AI payload removal and SQLite compaction completed")


def downgrade() -> None:
    # Removed historical payloads cannot be recovered by a downgrade.
    op.add_column("prompt_runs", sa.Column("assembled_prompt_json", sa.JSON(), nullable=True))
    op.add_column("routing_plan_items", sa.Column("raw_ai_response_json", sa.JSON(), nullable=True))
