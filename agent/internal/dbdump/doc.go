// Package dbdump is the agent side of the SQL dump download:
// the db_dump job handler and the sweeper. The handler runs pg_dump in a
// one-shot helper made from the database's own image, cuts its (already gzipped)
// output into 1 MiB chunks, seals each chunk to a per-request public key and
// stores it in db_dump_chunks. The private half of that key lives only in the
// panel's memory, so the table holds ciphertext and nothing here can read it
// back. No plaintext byte is written to disk, and no log line, audit row or error
// carries a password, a key, SQL or dump content: only ids, sizes and fixed codes.
package dbdump
