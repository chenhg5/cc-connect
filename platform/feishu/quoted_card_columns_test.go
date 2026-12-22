package feishu

import (
	"strconv"
	"testing"
)

func TestQuotedInteractiveCardColumnSet(t *testing.T) {
	for _, tc := range []struct{ name, card, want string }{
		{
			name: "raw columns with nested text",
			card: `{"body":{"tag":"body","property":{"elements":[
			  {"tag":"column_set","property":{"columns":[
			    {"tag":"column","property":{"elements":[
			      {"tag":"markdown","property":{"elements":[{"tag":"plain_text","property":{"content":"Service"}}]}}
			    ]}},
			    {"tag":"column","property":{"elements":[{"tag":"plain_text","property":{"content":"Unavailable"}}]}}
			  ]}}
			]}}}`,
			want: "Service\nUnavailable",
		},
		{
			name: "flat columns between siblings",
			card: `{"body":{"elements":[
			  {"tag":"plain_text","content":"Before"},
			  {"tag":"column_set","columns":[{"tag":"column","elements":[{"tag":"markdown","content":"Inside"}]}]},
			  {"tag":"plain_text","content":"After"}
			]}}`,
			want: "Before\nInside\nAfter",
		},
		{
			name: "raw header and body",
			card: `{"header":{"property":{"title":{"tag":"plain_text","property":{"content":"Alert"}}}},
			  "body":{"tag":"body","property":{"elements":[{"tag":"plain_text","property":{"content":"Timeout"}}]}}}`,
			want: "Alert\nTimeout",
		},
		{
			name: "empty columns",
			card: `{"body":{"elements":[{"tag":"column_set","property":{"columns":[]}}]}}`,
			want: "[interactive card]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"json_card":` + strconv.Quote(tc.card) + `}`
			if got := extractInteractiveCardText(raw); got != tc.want {
				t.Fatalf("quoted card = %q, want %q", got, tc.want)
			}
		})
	}
}
