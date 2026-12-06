-- 00025_book_lexicons.sql — per-book term lists for ASR biasing (CONTRACT
-- §2.21 "Book lexicon").
--
-- The ASR misspells invented proper nouns (fantasy names). A per-book list of
-- the names a listener will hear, fed to the recogniser as biasing terms, is
-- the fix; book_metadata.bias_terms only holds author/narrator/title tokens.
-- The lexicon step asks a model (AI_ROLES.lexicon) for that list from what
-- earmark knows about the book and stores each answer here.
--
--   * book_lexicons — append-only, one row per stored generation. The
--     "current" lexicon of a book is its newest row (highest id). terms is the
--     validated term array the step returned (CONTRACT §2.21 "Term"), bounded
--     by term_count (1..500), which the CHECK ties to the array's length, so a
--     reader never scans an unbounded document. recipe_id names the lexicon
--     recipe (§1.9) the answer was made under.
--     dropped_terms / dropped_variants count the terms, and the aliases /
--     sounds_like entries, the sanitiser dropped from the reply.
--   * The step is a new recipe step and a new runtime-settable step: the
--     recipes / current_recipes / model_settings / model_setting_events step
--     CHECKs are widened to admit 'lexicon'. Nothing else about them changes.
--   * pipeline_events.stage admits 'lexicon': a failed generation that would
--     have been stored appends stage lexicon / event error, the error class as
--     reason and the book in detail.book_dir. pipeline_events_lexicon_idx is a
--     partial index over those rows only, so the newest failure per book is an
--     index read whatever the size of the event log.
--
-- Locks. Widening a CHECK takes ACCESS EXCLUSIVE on its table and re-checks
-- the rows. All four tables are small (one row per recipe / per step / per
-- settings change). They are locked up front in the order their writers take
-- them — recipes before current_recipes (db.SetCurrentRecipes), model_settings
-- before model_setting_events (db.SetModelSetting) — under a 5s lock timeout,
-- so a concurrent writer only makes the migration wait and time out (retried
-- on the next boot). recipes is referenced by the stamped tables' foreign keys,
-- so a chunk or finding insert waits for the brief lock too. book_lexicons is
-- new: its foreign key to recipes takes SHARE ROW EXCLUSIVE on recipes, which
-- the ACCESS EXCLUSIVE already held covers. pipeline_events is locked last (no
-- writer of it takes any of the other four afterwards); re-adding its stage
-- CHECK scans the event log once (one short text column per row), and event
-- appends wait for it.

-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE recipes, current_recipes, model_settings, model_setting_events, pipeline_events IN ACCESS EXCLUSIVE MODE;

ALTER TABLE recipes
    DROP CONSTRAINT recipes_step_valid,
    ADD CONSTRAINT recipes_step_valid CHECK (step IN
        ('asr','propose','decide','propagate','scan','format','embed','lexicon'));
ALTER TABLE current_recipes
    DROP CONSTRAINT current_recipes_step_valid,
    ADD CONSTRAINT current_recipes_step_valid CHECK (step IN
        ('asr','propose','decide','propagate','scan','format','embed','lexicon'));
ALTER TABLE model_settings
    DROP CONSTRAINT model_settings_step_valid,
    ADD CONSTRAINT model_settings_step_valid CHECK (step IN ('propose', 'decide', 'scan', 'embed', 'lexicon'));
ALTER TABLE model_setting_events
    DROP CONSTRAINT model_setting_events_step_valid,
    ADD CONSTRAINT model_setting_events_step_valid CHECK (step IN ('propose', 'decide', 'scan', 'embed', 'lexicon'));

CREATE TABLE book_lexicons (
    id             BIGSERIAL   PRIMARY KEY,
    book_dir       TEXT        NOT NULL
                   CONSTRAINT book_lexicons_book_dir_valid CHECK (book_dir <> ''),
    asin           TEXT
                   CONSTRAINT book_lexicons_asin_valid CHECK (asin <> ''),
    recipe_id      TEXT        NOT NULL REFERENCES recipes (recipe_id),
    provider       TEXT        NOT NULL
                   CONSTRAINT book_lexicons_provider_valid CHECK (provider ~ '^[a-z][a-z0-9_-]{0,31}$'),
    model_alias    TEXT        NOT NULL
                   CONSTRAINT book_lexicons_model_alias_valid CHECK (model_alias <> '' AND char_length(model_alias) <= 256),
    model_resolved TEXT
                   CONSTRAINT book_lexicons_model_resolved_valid CHECK (model_resolved <> '' AND char_length(model_resolved) <= 256),
    web_search     BOOLEAN     NOT NULL,
    terms          JSONB       NOT NULL,
    term_count     INTEGER     NOT NULL
                   CONSTRAINT book_lexicons_term_count_valid CHECK (term_count BETWEEN 1 AND 500),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by     TEXT        NOT NULL
                   CONSTRAINT book_lexicons_created_by_valid CHECK (created_by <> '' AND char_length(created_by) <= 256),
    dropped_terms    INTEGER   NOT NULL DEFAULT 0
                     CONSTRAINT book_lexicons_dropped_terms_valid CHECK (dropped_terms >= 0),
    dropped_variants INTEGER   NOT NULL DEFAULT 0
                     CONSTRAINT book_lexicons_dropped_variants_valid CHECK (dropped_variants >= 0),
    CONSTRAINT book_lexicons_terms_array CHECK (jsonb_typeof(terms) = 'array' AND jsonb_array_length(terms) = term_count)
);
CREATE INDEX book_lexicons_book_dir_idx ON book_lexicons (book_dir, id DESC);
CREATE INDEX book_lexicons_asin_idx ON book_lexicons (asin, id DESC) WHERE asin IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION book_lexicons_append_only() RETURNS TRIGGER
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'book_lexicons is append-only: % refused', TG_OP
        USING ERRCODE = 'restrict_violation';
END $$;
-- +goose StatementEnd

CREATE TRIGGER book_lexicons_append_only
    BEFORE UPDATE OR DELETE ON book_lexicons
    FOR EACH ROW EXECUTE FUNCTION book_lexicons_append_only();

ALTER TABLE pipeline_events
    DROP CONSTRAINT pipeline_events_stage_check,
    ADD CONSTRAINT pipeline_events_stage_check CHECK (stage IN
        ('discover','enqueue','claim','transcribe','chunk','embed','eval',
         'done','fail','requeue','heartbeat','runner_availability','lexicon'));
CREATE INDEX pipeline_events_lexicon_idx ON pipeline_events ((detail ->> 'book_dir'), id DESC)
    WHERE stage = 'lexicon';

-- +goose Down
-- Lexicons are paid model answers, and the narrowed CHECKs cannot hold while a
-- 'lexicon' recipe, setting, settings event or pipeline event exists. Down
-- therefore REFUSES while any of them has a row, unless the session sets
-- earmark.allow_data_loss = 'on' (14's guard); then it deletes them
-- (model_setting_events' append-only trigger is disabled for that DELETE
-- only). Back them up first.
SET LOCAL lock_timeout = '5s';
LOCK TABLE recipes, current_recipes, model_settings, model_setting_events, pipeline_events, recipe_builds, book_lexicons
    IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF (EXISTS (SELECT 1 FROM book_lexicons)
        OR EXISTS (SELECT 1 FROM recipes WHERE step = 'lexicon')
        OR EXISTS (SELECT 1 FROM model_settings WHERE step = 'lexicon')
        OR EXISTS (SELECT 1 FROM model_setting_events WHERE step = 'lexicon')
        OR EXISTS (SELECT 1 FROM pipeline_events WHERE stage = 'lexicon'))
       AND COALESCE(current_setting('earmark.allow_data_loss', true), '') <> 'on' THEN
        RAISE EXCEPTION 'refusing to roll back migration 25: book_lexicons has % row(s); % lexicon recipe(s), % lexicon setting event(s), % lexicon failure event(s)',
            (SELECT count(*) FROM book_lexicons), (SELECT count(*) FROM recipes WHERE step = 'lexicon'),
            (SELECT count(*) FROM model_setting_events WHERE step = 'lexicon'),
            (SELECT count(*) FROM pipeline_events WHERE stage = 'lexicon')
            USING HINT = 'back the rows up, then set earmark.allow_data_loss = ''on'' for the session running the rollback';
    END IF;
END $$;
-- +goose StatementEnd

DROP INDEX pipeline_events_lexicon_idx;
DELETE FROM pipeline_events WHERE stage = 'lexicon';
ALTER TABLE pipeline_events
    DROP CONSTRAINT pipeline_events_stage_check,
    ADD CONSTRAINT pipeline_events_stage_check CHECK (stage IN
        ('discover','enqueue','claim','transcribe','chunk','embed','eval',
         'done','fail','requeue','heartbeat','runner_availability'));

DROP TABLE book_lexicons;
DROP FUNCTION book_lexicons_append_only();

DELETE FROM model_settings WHERE step = 'lexicon';
ALTER TABLE model_setting_events DISABLE TRIGGER model_setting_events_append_only;
DELETE FROM model_setting_events WHERE step = 'lexicon';
ALTER TABLE model_setting_events ENABLE TRIGGER model_setting_events_append_only;
DELETE FROM current_recipes WHERE step = 'lexicon';
DELETE FROM recipe_builds WHERE recipe_id IN (SELECT recipe_id FROM recipes WHERE step = 'lexicon');
DELETE FROM recipes WHERE step = 'lexicon';

ALTER TABLE recipes
    DROP CONSTRAINT recipes_step_valid,
    ADD CONSTRAINT recipes_step_valid CHECK (step IN
        ('asr','propose','decide','propagate','scan','format','embed'));
ALTER TABLE current_recipes
    DROP CONSTRAINT current_recipes_step_valid,
    ADD CONSTRAINT current_recipes_step_valid CHECK (step IN
        ('asr','propose','decide','propagate','scan','format','embed'));
ALTER TABLE model_settings
    DROP CONSTRAINT model_settings_step_valid,
    ADD CONSTRAINT model_settings_step_valid CHECK (step IN ('propose', 'decide', 'scan', 'embed'));
ALTER TABLE model_setting_events
    DROP CONSTRAINT model_setting_events_step_valid,
    ADD CONSTRAINT model_setting_events_step_valid CHECK (step IN ('propose', 'decide', 'scan', 'embed'));
