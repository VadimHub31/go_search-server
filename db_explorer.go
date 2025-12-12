package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type FieldInfo struct {
	ColumnName string
	ColumnType string
	IsNullable bool
	IsAutoID   bool
}

type TableSchema []FieldInfo
type DBSchema map[string]TableSchema

type APIHandler struct {
	connection *sql.DB
	structure  DBSchema
}

type JSON map[string]interface{}

func NewDBExplorer(conn *sql.DB) (http.Handler, error) {
	dbMap := DBSchema{}

	tableRows, err := conn.Query("SHOW TABLES")
	if err != nil {
		return nil, err
	}
	defer tableRows.Close()

	var tblNames []string
	for tableRows.Next() {
		var t string
		if err := tableRows.Scan(&t); err != nil {
			return nil, err
		}
		tblNames = append(tblNames, t)
	}

	for _, tbl := range tblNames {
		columnRows, err := conn.Query(fmt.Sprintf("SHOW FULL COLUMNS FROM %s", tbl))
		if err != nil {
			return nil, err
		}
		defer columnRows.Close()

		var tableFields TableSchema

		for columnRows.Next() {
			var f, t, nullStr, key, extra string
			var _coll, _default, _privs, _comment sql.NullString

			err := columnRows.Scan(&f, &t, &_coll, &nullStr, &key, &_default, &extra, &_privs, &_comment)
			if err != nil {
				return nil, err
			}

			tableFields = append(tableFields, FieldInfo{
				ColumnName: f,
				ColumnType: t,
				IsNullable: nullStr == "YES",
				IsAutoID:   extra == "auto_increment",
			})
		}

		dbMap[tbl] = tableFields
	}

	return &APIHandler{connection: conn, structure: dbMap}, nil
}

func (api *APIHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := strings.Trim(r.URL.Path, "/")
	if route == "" {
		api.handleListTables(w, r)
		return
	}

	parts := strings.Split(route, "/")
	tableName := parts[0]

	schema, exists := api.structure[tableName]
	if !exists {
		api.sendError(w, http.StatusNotFound, "unknown table")
		return
	}

	switch len(parts) {
	case 1:
		api.routeTable(w, r, tableName, schema, &schema[0])
	case 2:
		api.routeRecord(w, r, tableName, schema, &schema[0], parts[1])
	default:
		api.sendError(w, http.StatusNotFound, "not found")
	}
}

func (api *APIHandler) routeTable(w http.ResponseWriter, r *http.Request, table string, fields TableSchema, key *FieldInfo) {
	switch r.Method {
	case http.MethodGet:
		api.handleFetchTable(w, r, table, fields)
	case http.MethodPut:
		api.handleInsert(w, r, table, fields, key)
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (api *APIHandler) routeRecord(w http.ResponseWriter, r *http.Request, table string, fields TableSchema, key *FieldInfo, id string) {
	if !api.idIsValid(id) {
		api.sendError(w, http.StatusBadRequest, "invalid id")
		return
	}

	switch r.Method {
	case http.MethodGet:
		api.handleFetchOne(w, r, table, fields, key, id)
	case http.MethodPost:
		api.handleUpdate(w, r, table, fields, key, id)
	case http.MethodDelete:
		api.handleDelete(w, r, table, key, id)
	default:
		api.sendError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// GET /
func (api *APIHandler) handleListTables(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		api.sendError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var names []string
	for t := range api.structure {
		names = append(names, t)
	}
	sort.Strings(names)

	api.sendOK(w, JSON{"tables": names})
}

// GET /table?limit&offset
func (api *APIHandler) handleFetchTable(w http.ResponseWriter, r *http.Request, table string, fields TableSchema) {
	q := r.URL.Query()
	limit := api.readInt(q.Get("limit"), 5)
	offset := api.readInt(q.Get("offset"), 0)

	colNames := make([]string, len(fields))
	for i, f := range fields {
		colNames[i] = f.ColumnName
	}

	sqlQuery := fmt.Sprintf(
		"SELECT %s FROM %s LIMIT ? OFFSET ?",
		strings.Join(colNames, ", "), table,
	)
	rows, err := api.connection.QueryContext(r.Context(), sqlQuery, limit, offset)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer rows.Close()

	var output []JSON

	for rows.Next() {
		values := make([]interface{}, len(fields))
		ptrs := make([]interface{}, len(fields))
		for i := range values {
			ptrs[i] = &values[i]
		}

		if err := rows.Scan(ptrs...); err != nil {
			api.sendError(w, http.StatusInternalServerError, "scan error")
			return
		}

		rowMap := JSON{}
		for i, f := range fields {
			rowMap[f.ColumnName] = api.valFromSQL(values[i])
		}

		output = append(output, rowMap)
	}

	api.sendOK(w, JSON{"records": output})
}

// GET /table/id
func (api *APIHandler) handleFetchOne(w http.ResponseWriter, r *http.Request, table string, fields TableSchema, key *FieldInfo, id string) {
	colNames := make([]string, len(fields))
	for i, f := range fields {
		colNames[i] = f.ColumnName
	}

	query := fmt.Sprintf(
		"SELECT %s FROM %s WHERE %s = ?",
		strings.Join(colNames, ", "), table, key.ColumnName,
	)

	row := api.connection.QueryRowContext(r.Context(), query, id)

	values := make([]interface{}, len(fields))
	ptrs := make([]interface{}, len(fields))
	for i := range values {
		ptrs[i] = &values[i]
	}

	err := row.Scan(ptrs...)
	if err == sql.ErrNoRows {
		api.sendError(w, http.StatusNotFound, "record not found")
		return
	}
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, "internal error")
		return
	}

	result := JSON{}
	for i, f := range fields {
		result[f.ColumnName] = api.valFromSQL(values[i])
	}

	api.sendOK(w, JSON{"record": result})
}

// PUT /table
func (api *APIHandler) handleInsert(w http.ResponseWriter, r *http.Request, table string, fields TableSchema, key *FieldInfo) {
	body, _ := io.ReadAll(r.Body)
	defer r.Body.Close()

	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		api.sendError(w, http.StatusBadRequest, "invalid json")
		return
	}

	var names []string
	var marks []string
	var params []interface{}

	for _, f := range fields {
		if f.IsAutoID {
			continue
		}

		if incoming, ok := data[f.ColumnName]; ok {
			if !api.valueMatches(incoming, f) {
				api.sendError(w, http.StatusBadRequest, fmt.Sprintf("field %s have invalid type", f.ColumnName))
				return
			}
			names = append(names, f.ColumnName)
			marks = append(marks, "?")
			params = append(params, api.convertValue(incoming))
		} else if !f.IsNullable {
			defaultVal := api.makeDefault(f)
			names = append(names, f.ColumnName)
			marks = append(marks, "?")
			params = append(params, defaultVal)
		}
	}

	if len(names) == 0 {
		q := fmt.Sprintf("INSERT INTO %s () VALUES ()", table)
		res, err := api.connection.ExecContext(r.Context(), q)
		if err != nil {
			api.sendError(w, http.StatusInternalServerError, "insert failed")
			return
		}
		id, _ := res.LastInsertId()
		api.sendOK(w, JSON{key.ColumnName: id})
		return
	}

	q := fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES (%s)",
		table,
		strings.Join(names, ", "),
		strings.Join(marks, ", "),
	)

	res, err := api.connection.ExecContext(r.Context(), q, params...)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, "insert failed")
		return
	}

	id, _ := res.LastInsertId()
	api.sendOK(w, JSON{key.ColumnName: id})
}

// POST /table/id
func (api *APIHandler) handleUpdate(w http.ResponseWriter, r *http.Request, table string, fields TableSchema, key *FieldInfo, id string) {
	body, _ := io.ReadAll(r.Body)
	defer r.Body.Close()

	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		api.sendError(w, http.StatusBadRequest, "invalid json")
		return
	}

	if _, exists := data[key.ColumnName]; exists {
		api.sendError(w, http.StatusBadRequest, fmt.Sprintf("field %s have invalid type", key.ColumnName))
		return
	}

	var upParts []string
	var params []interface{}
	for _, f := range fields {
		if f.ColumnName == key.ColumnName {
			continue
		}

		if v, ok := data[f.ColumnName]; ok {
			if !api.valueMatches(v, f) {
				api.sendError(w, http.StatusBadRequest, fmt.Sprintf("field %s have invalid type", f.ColumnName))
				return
			}
			upParts = append(upParts, fmt.Sprintf("%s = ?", f.ColumnName))
			params = append(params, api.convertValue(v))
		}
	}

	if len(upParts) == 0 {
		api.sendOK(w, JSON{"updated": 0})
		return
	}

	params = append(params, id)

	sqlQuery := fmt.Sprintf(
		"UPDATE %s SET %s WHERE %s = ?",
		table,
		strings.Join(upParts, ", "),
		key.ColumnName,
	)

	res, err := api.connection.ExecContext(r.Context(), sqlQuery, params...)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, "update failed")
		return
	}

	count, _ := res.RowsAffected()
	api.sendOK(w, JSON{"updated": count})
}

// DELETE /table/id
func (api *APIHandler) handleDelete(w http.ResponseWriter, r *http.Request, table string, key *FieldInfo, id string) {
	q := fmt.Sprintf("DELETE FROM %s WHERE %s = ?", table, key.ColumnName)

	res, err := api.connection.ExecContext(r.Context(), q, id)
	if err != nil {
		api.sendError(w, http.StatusInternalServerError, "delete failed")
		return
	}

	n, _ := res.RowsAffected()
	api.sendOK(w, JSON{"deleted": n})
}

func (api *APIHandler) sendOK(w http.ResponseWriter, payload JSON) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(JSON{"response": payload})
}

func (api *APIHandler) sendError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(JSON{"error": msg})
}

func (api *APIHandler) idIsValid(s string) bool {
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func (api *APIHandler) readInt(s string, def int) int {
	if s == "" {
		return def
	}
	if v, err := strconv.Atoi(s); err == nil && v >= 0 {
		return v
	}
	return def
}

func (api *APIHandler) valFromSQL(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

func (api *APIHandler) makeDefault(f FieldInfo) interface{} {
	ctype := strings.ToLower(f.ColumnType)

	switch {
	case strings.Contains(ctype, "int"):
		return 0
	case strings.Contains(ctype, "decimal"),
		strings.Contains(ctype, "numeric"),
		strings.Contains(ctype, "float"),
		strings.Contains(ctype, "double"):
		return 0
	case strings.Contains(ctype, "char"),
		strings.Contains(ctype, "text"):
		return ""
	case strings.Contains(ctype, "bool"),
		strings.Contains(ctype, "bit"):
		return 0
	default:
		return ""
	}
}

func (api *APIHandler) valueMatches(val interface{}, f FieldInfo) bool {
	if val == nil {
		return f.IsNullable
	}

	t := strings.ToLower(f.ColumnType)

	switch {
	case strings.Contains(t, "int"), strings.Contains(t, "bigint"):
		_, fOk := val.(float64)
		_, sOk := val.(string)
		return fOk || sOk
	case strings.Contains(t, "char"), strings.Contains(t, "text"):
		_, ok := val.(string)
		return ok
	default:
		_, ok := val.(string)
		return ok
	}
}

func (api *APIHandler) convertValue(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return v
}
