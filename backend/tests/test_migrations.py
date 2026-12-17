"""
Alembic migration round-trip test.

Verifies that:
1. upgrade head applies all migrations cleanly to a fresh SQLite DB.
2. downgrade -1 from head can be applied without errors.
3. re-upgrade head succeeds after a downgrade.

These tests run against a temporary SQLite file and do NOT touch the
application database.  They require no Redis, Immich, or OpenAI.
"""
import os
import tempfile
from unittest.mock import patch
import pytest
from alembic.config import Config
from alembic import command
from sqlalchemy import create_engine, inspect, text
from sqlalchemy.engine import Connection


@pytest.fixture(scope="module")
def alembic_cfg():
    """Return an Alembic Config pointing at the repo alembic.ini."""
    here = os.path.dirname(os.path.abspath(__file__))
    ini_path = os.path.join(here, "..", "alembic.ini")
    cfg = Config(ini_path)
    return cfg


def _run_with_temp_db(alembic_cfg: Config, fn):
    """Execute *fn(cfg)* against a fresh temporary SQLite database."""
    with tempfile.NamedTemporaryFile(suffix=".db", delete=False) as f:
        tmp_path = f.name
    try:
        cfg = Config(alembic_cfg.config_file_name)
        cfg.set_main_option("sqlalchemy.url", f"sqlite:///{tmp_path}")
        with patch.dict(os.environ, {"ALEMBIC_DATABASE_URL": f"sqlite:///{tmp_path}"}):
            fn(cfg)
    finally:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass


def test_upgrade_head(alembic_cfg):
    """All pending migrations apply to a blank DB without error."""
    def run(cfg):
        command.upgrade(cfg, "head")

    _run_with_temp_db(alembic_cfg, run)


def test_downgrade_minus_one(alembic_cfg):
    """Can downgrade one step from head without error."""
    def run(cfg):
        command.upgrade(cfg, "head")
        command.downgrade(cfg, "-1")

    _run_with_temp_db(alembic_cfg, run)


def test_upgrade_after_downgrade(alembic_cfg):
    """Re-upgrading after a downgrade returns to head cleanly."""
    def run(cfg):
        command.upgrade(cfg, "head")
        command.downgrade(cfg, "-1")
        command.upgrade(cfg, "head")

    _run_with_temp_db(alembic_cfg, run)


def test_full_downgrade_and_reupgrade(alembic_cfg):
    """Downgrade all the way to base, then upgrade back to head."""
    def run(cfg):
        command.upgrade(cfg, "head")
        command.downgrade(cfg, "base")
        command.upgrade(cfg, "head")

    _run_with_temp_db(alembic_cfg, run)


def test_app_settings_constraints_support_atomic_user_key_upsert(alembic_cfg):
    def run(cfg):
        command.upgrade(cfg, "d0e1f2a3b4c5")
        engine = create_engine(cfg.get_main_option("sqlalchemy.url"))
        with engine.begin() as connection:
            connection.execute(text(
                """
                INSERT INTO app_settings ("key", value, id, user_id)
                VALUES ('timezone', 'UTC', 'legacy-id', 'user-1')
                """
            ))
        command.upgrade(cfg, "head")

        inspector = inspect(engine)
        assert inspector.get_pk_constraint("app_settings")["constrained_columns"] == ["id"]
        assert any(
            constraint["column_names"] == ["user_id", "key"]
            for constraint in inspector.get_unique_constraints("app_settings")
        )
        with engine.begin() as connection:
            connection.execute(text(
                """
                INSERT INTO app_settings (id, user_id, "key", value)
                VALUES ('new-id', 'user-1', 'timezone', 'America/Los_Angeles')
                ON CONFLICT (user_id, "key")
                DO UPDATE SET value = excluded.value
                """
            ))
            value = connection.execute(text(
                """
                SELECT value FROM app_settings
                WHERE user_id = 'user-1' AND "key" = 'timezone'
                """
            )).scalar_one()
        assert value == "America/Los_Angeles"

    _run_with_temp_db(alembic_cfg, run)


def test_oidc_upgrade_preserves_existing_accounts_and_data_but_revokes_password_sessions(alembic_cfg):
    def run(cfg):
        command.upgrade(cfg, "1b2c3d4e5f6a")
        engine = create_engine(cfg.get_main_option("sqlalchemy.url"))
        try:
            with engine.begin() as connection:
                connection.execute(text(
                    "INSERT INTO users (id, email, username, hashed_password, role, is_active, force_password_change) "
                    "VALUES ('original', 'owner@example.test', 'owner', 'existing-hash', 'admin', 1, 1)"
                ))
                connection.execute(text(
                    "INSERT INTO user_sessions (id, user_id, expires_at) "
                    "VALUES ('old-session', 'original', '2099-01-01')"
                ))
                connection.execute(text(
                    "INSERT INTO app_settings (id, user_id, key, value) "
                    "VALUES ('original-setting', 'original', 'timezone', 'UTC')"
                ))
            command.upgrade(cfg, "head")
            with engine.connect() as connection:
                account = connection.execute(text("SELECT * FROM users WHERE id='original'")).mappings().one()
                assert account["username"] == "owner" and account["role"] == "admin"
                assert account["hashed_password"] == "existing-hash"
                assert account["oidc_subject"] is None
                assert account["force_password_change"] == 0
                assert connection.execute(text("SELECT COUNT(*) FROM user_sessions")).scalar_one() == 0
                assert connection.execute(text(
                    "SELECT value FROM app_settings WHERE id='original-setting'"
                )).scalar_one() == "UTC"
        finally:
            engine.dispose()
    _run_with_temp_db(alembic_cfg, run)


def test_ai_payload_removal_preserves_rows_and_processing_state(alembic_cfg):
    def run(cfg):
        command.upgrade(cfg, "2c3d4e5f6a7b")
        engine = create_engine(cfg.get_main_option("sqlalchemy.url"))
        try:
            with engine.begin() as connection:
                connection.execute(text(
                    "INSERT INTO assets (id,user_id,immich_id) VALUES ('asset','owner','immich')"
                ))
                connection.execute(text(
                    "INSERT INTO prompt_runs (id,asset_id,provider_name,status,created_at,assembled_prompt_json) "
                    "VALUES ('old','asset','fake','failed','2026-01-01',:payload),"
                    "('new','asset','fake','success','2026-01-02',:payload)"
                ), {"payload": '"' + "x" * 500_000 + '"'})
                connection.execute(text(
                    "INSERT INTO routing_plans (id,user_id,scope_json,archived) "
                    "VALUES ('plan','owner','{}',1)"
                ))
                connection.execute(text(
                    "INSERT INTO routing_plan_items (id,user_id,plan_id,asset_id,suggested_description,raw_ai_response_json) "
                    "VALUES ('item','owner','plan','asset','Keep this description',:payload)"
                ), {"payload": '"' + "y" * 500_000 + '"'})
            with engine.connect() as connection:
                before = connection.execute(text("PRAGMA page_count")).scalar_one()
            command.upgrade(cfg, "head")
            assert "assembled_prompt_json" not in {
                column["name"] for column in inspect(engine).get_columns("prompt_runs")
            }
            assert "raw_ai_response_json" not in {
                column["name"] for column in inspect(engine).get_columns("routing_plan_items")
            }
            with engine.connect() as connection:
                assert connection.execute(text("SELECT COUNT(*) FROM prompt_runs")).scalar_one() == 2
                assert connection.execute(text(
                    "SELECT routing_processed,routing_last_status,routing_last_prompt_id FROM assets"
                )).one() == (1, "success", "new")
                assert connection.execute(text(
                    "SELECT suggested_description FROM routing_plan_items"
                )).scalar_one() == "Keep this description"
                assert connection.execute(text("PRAGMA integrity_check")).scalar_one() == "ok"
                assert connection.execute(text("PRAGMA page_count")).scalar_one() < before
            original = Connection.execute

            def no_second_vacuum(connection, statement, *args, **kwargs):
                assert str(statement).strip().upper() != "VACUUM"
                return original(connection, statement, *args, **kwargs)

            with patch.object(Connection, "execute", no_second_vacuum):
                command.upgrade(cfg, "head")
        finally:
            engine.dispose()
    _run_with_temp_db(alembic_cfg, run)


def test_interrupted_compaction_retries_without_repeating_column_removal(alembic_cfg):
    def run(cfg):
        command.upgrade(cfg, "3d4e5f6a7b8c")
        original = Connection.execute

        def fail_vacuum(connection, statement, *args, **kwargs):
            if str(statement).strip().upper() == "VACUUM":
                raise RuntimeError("Simulated disk-space failure")
            return original(connection, statement, *args, **kwargs)

        with patch.object(Connection, "execute", fail_vacuum):
            with pytest.raises(RuntimeError, match="disk-space failure"):
                command.upgrade(cfg, "head")
        engine = create_engine(cfg.get_main_option("sqlalchemy.url"))
        try:
            assert "assembled_prompt_json" not in {
                column["name"] for column in inspect(engine).get_columns("prompt_runs")
            }
            with engine.connect() as connection:
                assert connection.execute(text("SELECT version_num FROM alembic_version")).scalar_one() == "3d4e5f6a7b8c"
            command.upgrade(cfg, "head")
        finally:
            engine.dispose()
    _run_with_temp_db(alembic_cfg, run)
