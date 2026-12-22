# shellcheck shell=bash
# call-archive.sh — the pg_dump arguments that leave the rows of the call
# archive out of a dump of the ctx database.
#
# Sourced by backup.sh and coverage.sh, the scripts that copy the whole
# database. context_call_archive (migration 204) holds the request and response
# bodies of real model calls: prompts with the block content of every recorded
# tenant. Its rows stay out of both; its definition stays in, so a restore
# creates the table and its chunks empty. A hypertable keeps its rows in chunk
# tables (_timescaledb_internal._hyper_<id>_<n>_chunk, and <chunk>_compressed
# for a compressed one), not in the parent: the data of the parent and of every
# table under the hypertable's chunk prefix is left out. The prefix is a
# pattern, so a chunk created between this lookup and the dump falls under it
# too. Before 204 there is no table and nothing is left out.
#
# CTX_CALL_ARCHIVE_EXCLUDE_SQL answers one pg_dump argument per line; any
# schema, so that a search_path that does not name the table's schema cannot
# turn the lookup into "no table". A caller whose lookup fails makes no dump
# (fail-closed): one without the exclusions would carry the archive.
# shellcheck disable=SC2034 # read by the scripts that source this file
CTX_CALL_ARCHIVE_EXCLUDE_SQL="
SELECT format('--exclude-table-data=%I.%I', n.nspname, c.relname)
  FROM pg_catalog.pg_class c
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relname = 'context_call_archive' AND c.relkind IN ('r', 'p')
UNION ALL
SELECT format('--exclude-table-data=%I.%I_*', h.associated_schema_name, h.associated_table_prefix)
  FROM _timescaledb_catalog.hypertable h
 WHERE h.table_name = 'context_call_archive'"
