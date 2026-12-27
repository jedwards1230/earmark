package db

import (
	"context"
	"errors"
	"testing"

	"github.com/pashagolub/pgxmock/v6"
)

func TestEdgeChunkID(t *testing.T) {
	const job = "11111111-1111-1111-1111-111111111111"
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		last bool
		rows *pgxmock.Rows
		err  error
		want string
	}{
		{name: "first", rows: pgxmock.NewRows([]string{"id"}).AddRow("c0"), want: "c0"},
		{name: "last", last: true, rows: pgxmock.NewRows([]string{"id"}).AddRow("c9"), want: "c9"},
		{name: "track without chunks", rows: pgxmock.NewRows([]string{"id"})},
		{name: "query fails", err: boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, err := pgxmock.NewPool(pgxmock.QueryMatcherOption(pgxmock.QueryMatcherEqual))
			if err != nil {
				t.Fatal(err)
			}
			defer mock.Close()
			sql := firstChunkSQL
			if tc.last {
				sql = lastChunkSQL
			}
			q := mock.ExpectQuery(sql).WithArgs(job)
			if tc.err != nil {
				q.WillReturnError(tc.err)
			} else {
				q.WillReturnRows(tc.rows)
			}
			got, err := edgeChunkID(context.Background(), mock, job, tc.last)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("got %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
