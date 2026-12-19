// Package migrations mete dentro del binario los ficheros de migración.
//
// Son `NNNN_nombre.up.sql`, numerados. La imagen lleva los de su versión y
// ninguno más: el Dockerfile borra los que pasan de ESQUEMA antes de compilar,
// así que la 2.1.0 llega hasta el 0006 y la 2.2.0 trae además el 0007.
package migrations

import "embed"

//go:embed *.up.sql
var FS embed.FS
