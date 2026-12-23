package obs

import "github.com/jackc/pgx/v5/pgtype"

func textOf(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }
