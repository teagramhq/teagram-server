package store

import (
	"reflect"
	"strconv"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

// sqlc gives the two user queries unrelated row types, and the viewer path copies
// one into the other. A column the copy misses would read as zero, so each must
// arrive with its own value.
func TestViewerRowCarriesEveryUserColumn(t *testing.T) {
	t.Parallel()
	var row db.UsersByIDForViewerRow
	next := 0
	fillColumns(reflect.ValueOf(&row).Elem(), &next)

	source := reflect.ValueOf(row)
	got := reflect.ValueOf(userRowFromViewerRow(row))
	for i := range got.NumField() {
		name := got.Type().Field(i).Name
		from := source.FieldByName(name)
		switch {
		case !from.IsValid():
			t.Errorf("UsersByIDForViewer does not select %s", name)
		case got.Field(i).IsZero() || !reflect.DeepEqual(got.Field(i).Interface(), from.Interface()):
			t.Errorf("column %s = %v, want %v", name, got.Field(i).Interface(), from.Interface())
		}
	}
}

// fillColumns gives every column a value that is not zero and, where the type
// allows, unlike its neighbours'.
func fillColumns(v reflect.Value, next *int) {
	*next++
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillColumns(v.Elem(), next)
	case reflect.Struct:
		for _, field := range v.Fields() {
			if field.CanSet() {
				fillColumns(field, next)
			}
		}
	case reflect.Bool:
		v.SetBool(true)
	case reflect.String:
		v.SetString(strconv.Itoa(*next))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(*next))
	}
}
