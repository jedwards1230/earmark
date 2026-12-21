-- 00030_text_search_fold.sql — punctuation-insensitive substring matching for
-- text search (CONTRACT §2.2.1 text_search_audiobooks, db.TextSearch /
-- db.TextSearchInBook).
--
-- search_fold(text) is the one normal form both sides of the substring match
-- go through: the chunk text and the user's query. It deletes apostrophes
-- (ASCII ', ’ U+2019, ‘ U+2018, ʼ U+02BC, so "O'Brien" and "OBrien" both fold to
-- "obrien" and "don't" to "dont"), lowercases, turns every run of characters
-- that are not letters or digits into one space (so "Time-Turner," and "time
-- turner" agree), and trims. Nemotron transcripts carry casing and punctuation;
-- parakeet's did not, so a quote typed without its inner comma stopped
-- substring-matching once a book was re-transcribed.
--
-- Locale-independent: the input is cast to the ICU root collation
-- ("und-x-icu"), so lower() and the [:alnum:] class follow Unicode (ICU
-- u_isalnum, root-locale case mapping) whatever the database's LC_CTYPE. On a
-- cluster initdb'd with LC_CTYPE=C, plain lower() leaves É alone and [:alnum:]
-- is ASCII only, so "Zoë" would fold to "zo". Same choice as correction_key
-- (migration 00013). db.SearchFoldRunes is the Go copy (snippet centring);
-- TestIntegrationSearchFoldMatchesGo pins the two together on a C-locale
-- database.
--
-- IMMUTABLE so it can key an index: every function it calls is IMMUTABLE, and
-- the SQL-standard body (RETURN, no string) binds them and the collation when it
-- is created, so no search_path can redirect them later. (An ICU library upgrade
-- that changes Unicode properties would call for a REINDEX, like any ICU
-- collation.)
--
-- transcript_chunks_text_fold_trgm_idx is a trigram GIN index on
-- search_fold(text): it serves `search_fold(c.text) LIKE '%' || search_fold($1)
-- || '%'`. An expression index rather than a stored generated column because
-- adding a stored column rewrites transcript_chunks under ACCESS EXCLUSIVE and
-- rebuilds every index on it, the HNSW one included. Measured on a 43,912-row,
-- 443 MB copy (PG 18.7, maintenance_work_mem 64MB, no parallel workers): the
-- rewrite took 13–24 s and its GIN index another 10 s, all with search and the
-- embed worker blocked; this index takes ~14 s and holds only SHARE. Production
-- (NFS) runs about 3x slower: re-writing every chunk row took ~80 s there
-- (00002's note) and 25 s on that machine. That puts the rewrite at or past the
-- 90 s migrateDeadline, and this build at roughly 30-45 s.
--
-- The existing transcript_chunks_text_trgm_idx stays: the `c.text % $1` arm of
-- the search still uses it (pg_trgm already lowercases and splits words on
-- non-alphanumerics, so that arm needs no fold).
--
-- Locks. SHARE on transcript_chunks for the build, taken up front under a 5s
-- lock timeout like every migration here: reads (search, the dashboard) carry
-- on, and only chunk writes (the embed worker, a requeue) wait for it.

-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE transcript_chunks IN SHARE MODE;
CREATE FUNCTION search_fold(t TEXT) RETURNS TEXT
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    RETURN btrim(regexp_replace(lower(regexp_replace(t COLLATE "und-x-icu", '[''’‘ʼ]', '', 'g')),
                                '[^[:alnum:]]+', ' ', 'g'));
CREATE INDEX transcript_chunks_text_fold_trgm_idx ON transcript_chunks USING gin (search_fold(text) gin_trgm_ops);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP INDEX transcript_chunks_text_fold_trgm_idx;
DROP FUNCTION search_fold(TEXT);
