# Secure Dynamic Query Builder

This package provides a reusable, parameterized dynamic query builder for `sqlx`, raw SQL, and MySQL.

## Features

- **Parameterized SQL**: Generates `?` placeholders and argument slices to prevent SQL injection.
- **Allowlist Column Resolution**: Maps request field names strictly against struct fields via `db` tags, `json` tags, field names (case-insensitive), or `ToSnakeCase` fallback (`query_builder.go`).
- **Sensitive Field Blocking**: Blocks filtering and sorting on sensitive fields (`Password`, `Token`, `Secret`, `Key`, `Salt`).
- **Dynamic Filtering**: Supports `equals`, `contains`, `in`, `between`, `gt`, `gte`, `lt`, `lte`, and `ne` (`raw_builder.go`).
- **Dynamic Sorting**: Resolves `colId` against struct columns and restricts sort direction to `ASC` or `DESC`.
- **Pagination Clamping**: Defaults `page` to `1`, `page_size` to `10`, and clamps `page_size` to a maximum of `100`.
- **Deterministic Clause Ordering**: Sorts filter keys before generating `WHERE` clauses so SQL output and placeholder ordering are stable.

## Files

- `types.go` — `DynamicFilter`, `Filter`, `SortModel`, and `PreloadEntity` request/model structs.
- `query_builder.go` — `GetDBFieldName`, `ToSnakeCase`, `db`/`json` tag extraction, and sensitive field blocking.
- `raw_builder.go` — `BuildRawQuery` returning `*SQLQueryResult` (`WhereSQL`, `OrderBy`, `Limit`, `Offset`, `Args`).

## Usage

### 1. Define a Filter Payload

```go
import "github.com/Roisfaozi/go-clean-boilerplate/pkg/querybuilder"

sortModels := []querybuilder.SortModel{
	{ColId: "username", Sort: "asc"},
}

filterPayload := &querybuilder.DynamicFilter{
	Filter: map[string]querybuilder.Filter{
		"username": {Type: "contains", From: "admin"},
		"status":   {Type: "equals", From: "active"},
	},
	Sort:     &sortModels,
	Page:     1,
	PageSize: 20,
}
```

### 2. Build Parameterized SQL for `sqlx`

```go
func (r *userRepository) FindAllDynamic(ctx context.Context, filter *querybuilder.DynamicFilter) ([]*entity.User, error) {
	result, err := querybuilder.BuildRawQuery(entity.User{}, filter)
	if err != nil {
		return nil, err
	}

	query := "SELECT * FROM users WHERE deleted_at = 0"
	args := []any{}

	if result.WhereSQL != "" {
		query += " AND " + result.WhereSQL
		args = append(args, result.Args...)
	}
	if result.OrderBy != "" {
		query += " ORDER BY " + result.OrderBy
	}

	query += " LIMIT ? OFFSET ?"
	args = append(args, result.Limit, result.Offset)

	var users []*entity.User
	if err := r.db.SelectContext(ctx, &users, query, args...); err != nil {
		return nil, err
	}
	return users, nil
}
```

## Supported Operators

| Operator   | Generated MySQL SQL        | Notes                                |
| :--------- | :------------------------- | :----------------------------------- |
| `equals`   | `col = ?`                  | Exact match                          |
| `ne`       | `col != ?`                 | Not equal                            |
| `contains` | `col LIKE ?`               | Binds `%value%`                      |
| `in`       | `col IN (?, ...)`          | Requires slice/array; empty → `1=0`  |
| `between`  | `col BETWEEN ? AND ?`      | Uses `From` and `To`                 |
| `gt`       | `col > ?`                  | Greater than                         |
| `gte`      | `col >= ?`                 | Greater than or equal                |
| `lt`       | `col < ?`                  | Less than                            |
| `lte`      | `col <= ?`                 | Less than or equal                   |

## Testing

Run unit tests:

```bash
go test -v ./pkg/querybuilder/...
```
