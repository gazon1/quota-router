package admin

import (
	"reflect"

	"github.com/gazon1/quota-router/internal/config"
)

// cloneConfig returns a deep copy of c. The copy is needed because
// configFromOperator changes mutable maps, slices, and pointers while
// building an effective configuration, and the base config must remain
// untouched for validation, rollback, and provenance.
func cloneConfig(c config.Config) config.Config {
	value := reflect.ValueOf(c)
	out := reflect.New(value.Type()).Elem()
	cloneReflectValue(out, value)
	return out.Interface().(config.Config)
}

func cloneReflectValue(dst, src reflect.Value) {
	if !src.IsValid() {
		return
	}
	switch src.Kind() {
	case reflect.Ptr:
		if src.IsNil() {
			return
		}
		if dst.IsNil() {
			dst.Set(reflect.New(src.Type().Elem()))
		}
		cloneReflectValue(dst.Elem(), src.Elem())
	case reflect.Map:
		if src.IsNil() {
			return
		}
		if dst.IsNil() {
			dst.Set(reflect.MakeMap(src.Type()))
		}
		for _, key := range src.MapKeys() {
			srcVal := src.MapIndex(key)
			dstVal := reflect.New(srcVal.Type()).Elem()
			cloneReflectValue(dstVal, srcVal)
			dst.SetMapIndex(key, dstVal)
		}
	case reflect.Slice:
		if src.IsNil() {
			return
		}
		if dst.IsNil() {
			dst.Set(reflect.MakeSlice(src.Type(), src.Len(), src.Len()))
		}
		for i := 0; i < src.Len(); i++ {
			srcVal := src.Index(i)
			dstVal := reflect.New(srcVal.Type()).Elem()
			cloneReflectValue(dstVal, srcVal)
			dst.Index(i).Set(dstVal)
		}
	case reflect.Struct:
		for i := range src.NumField() {
			cloneReflectValue(dst.Field(i), src.Field(i))
		}
	default:
		dst.Set(src)
	}
}
