package main

// migrate — la herramienta de migraciones que viaja dentro del binario de `api`.
//
//	/api migrate up        aplica lo que falte, en orden
//	/api migrate version   dice en qué versión está la base de datos
//
// Los ficheros son `migrations/NNNN_nombre.up.sql`, numerados, y van dentro
// del binario. La imagen lleva los de su versión y ninguno más. La base de
// datos apunta por dónde va en `schema_migrations`, una sola fila con
// `version` y `dirty`, el mismo formato que golang-migrate.
//
// Lo que hace que se pueda poner en un hook que corre una y otra vez:
//
//   - Es idempotente: lo ya aplicado no se vuelve a aplicar, y la décima
//     ejecución termina enseguida con código 0.
//   - Dos ejecuciones a la vez no pisan una a la otra: la segunda espera al
//     bloqueo de la primera (`pg_advisory_lock`) y luego ya no encuentra nada.
//   - Si la base de datos va por delante de lo que conoce la imagen, se niega
//     a seguir: una migración aplicada que no sabe deshacer no la toca nadie.
//   - Una migración que empieza por `-- migrate:no-transaction` (un CREATE
//     INDEX CONCURRENTLY) se aplica fuera de transacción, con `dirty` a true
//     mientras dura. Si se corta a medias, la siguiente ejecución lo ve y se
//     para.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/fjvela/kubernetes-101/docker/api/migrations"
	"github.com/jackc/pgx/v5"
)

var patron = regexp.MustCompile(`^(\d{4})_[a-z0-9_]+\.up\.sql$`)

const sinTransaccion = "-- migrate:no-transaction"

// Cualquier número fijo vale, con tal de que todas las ejecuciones usen el
// mismo. Este es «tienda» en ASCII.
const claveBloqueo int64 = 0x7469656E6461

type migracion struct {
	numero int
	nombre string
}

// lista devuelve las migraciones que trae esta imagen, en orden.
func lista() ([]migracion, error) {
	entradas, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return nil, err
	}
	var encontradas []migracion
	for _, e := range entradas {
		if m := patron.FindStringSubmatch(e.Name()); m != nil {
			n, _ := strconv.Atoi(m[1])
			encontradas = append(encontradas, migracion{n, e.Name()})
		}
	}
	sort.Slice(encontradas, func(i, j int) bool { return encontradas[i].numero < encontradas[j].numero })
	return encontradas, nil
}

func ultimaConocida() (int, error) {
	l, err := lista()
	if err != nil || len(l) == 0 {
		return 0, err
	}
	return l[len(l)-1].numero, nil
}

func estado(ctx context.Context, cn *pgx.Conn, crear bool) (version int, sucia bool, err error) {
	if crear {
		_, err = cn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
			version BIGINT NOT NULL,
			dirty BOOLEAN NOT NULL)`)
	} else {
		var existe bool
		err = cn.QueryRow(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&existe)
		if err == nil && !existe {
			return 0, false, nil
		}
	}
	if err != nil {
		return 0, false, err
	}
	err = cn.QueryRow(ctx, "SELECT version, dirty FROM schema_migrations").Scan(&version, &sucia)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return version, sucia, err
}

// apuntar deja en schema_migrations la versión por la que va la base.
func apuntar(ctx context.Context, tx pgx.Tx, version int, sucia bool) error {
	if _, err := tx.Exec(ctx, "DELETE FROM schema_migrations"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, dirty) VALUES ($1, $2)", version, sucia)
	return err
}

// apuntarAparte hace lo mismo en una transacción solo para eso.
func apuntarAparte(ctx context.Context, cn *pgx.Conn, version int, sucia bool) error {
	return pgx.BeginFunc(ctx, cn, func(tx pgx.Tx) error { return apuntar(ctx, tx, version, sucia) })
}

// ejecutar manda el fichero entero por el protocolo simple, que es el que
// admite varias sentencias seguidas.
func ejecutar(ctx context.Context, cn *pgx.Conn, sql string) error {
	_, err := cn.PgConn().Exec(ctx, sql).ReadAll()
	return err
}

func subir(ctx context.Context) (int, error) {
	pendientesImagen, err := lista()
	if err != nil {
		return 1, err
	}
	conocida, _ := ultimaConocida()

	cn, err := conectar(ctx)
	if err != nil {
		return 1, err
	}
	defer cn.Close(context.Background())

	fmt.Printf("migrate: esperando el bloqueo de migraciones en %s\n", dbHost)
	if _, err := cn.Exec(ctx, "SELECT pg_advisory_lock($1)", claveBloqueo); err != nil {
		return 1, err
	}
	defer cn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", claveBloqueo)

	actual, sucia, err := estado(ctx, cn, true)
	if err != nil {
		return 1, err
	}
	if sucia {
		fmt.Fprintf(os.Stderr, "migrate: la migración %04d quedó a medias (dirty). "+
			"Revisa la base de datos a mano y corrige schema_migrations antes de seguir.\n", actual)
		return 1, nil
	}
	if actual > conocida {
		fmt.Fprintf(os.Stderr, "migrate: la base de datos está en la versión %d y esta imagen "+
			"solo conoce hasta la %d. No sé deshacer lo que no conozco: me niego a seguir.\n", actual, conocida)
		return 1, nil
	}

	var pendientes []migracion
	for _, m := range pendientesImagen {
		if m.numero > actual {
			pendientes = append(pendientes, m)
		}
	}
	if len(pendientes) == 0 {
		fmt.Printf("migrate: el esquema ya está en %d, nada que migrar\n", actual)
		return 0, nil
	}

	for _, m := range pendientes {
		contenido, err := fs.ReadFile(migrations.FS, m.nombre)
		if err != nil {
			return 1, err
		}
		sql := string(contenido)
		if strings.HasPrefix(strings.TrimSpace(sql), sinTransaccion) {
			if err := apuntarAparte(ctx, cn, m.numero, true); err != nil {
				return 1, err
			}
			if err := ejecutar(ctx, cn, sql); err != nil {
				return 1, fmt.Errorf("%s: %w", m.nombre, err)
			}
			if err := apuntarAparte(ctx, cn, m.numero, false); err != nil {
				return 1, err
			}
			fmt.Printf("migrate: %s aplicada (sin transacción)\n", m.nombre)
			continue
		}
		err = pgx.BeginFunc(ctx, cn, func(tx pgx.Tx) error {
			if err := ejecutar(ctx, cn, sql); err != nil {
				return fmt.Errorf("%s: %w", m.nombre, err)
			}
			return apuntar(ctx, tx, m.numero, false)
		})
		if err != nil {
			return 1, err
		}
		fmt.Printf("migrate: %s aplicada\n", m.nombre)
	}
	fmt.Printf("migrate: el esquema queda en %d\n", pendientes[len(pendientes)-1].numero)
	return 0, nil
}

func verVersion(ctx context.Context) (int, error) {
	cn, err := conectar(ctx)
	if err != nil {
		return 1, err
	}
	defer cn.Close(context.Background())
	actual, sucia, err := estado(ctx, cn, false)
	if err != nil {
		return 1, err
	}
	if sucia {
		fmt.Printf("%d (dirty)\n", actual)
	} else {
		fmt.Println(actual)
	}
	return 0, nil
}

func migrar(argumentos []string) int {
	orden := ""
	if len(argumentos) > 0 {
		orden = argumentos[0]
	}
	if orden != "up" && orden != "version" {
		fmt.Fprintln(os.Stderr, "uso: migrate up | migrate version")
		return 2
	}
	ctx := context.Background()
	var codigo int
	var err error
	if orden == "up" {
		codigo, err = subir(ctx)
	} else {
		codigo, err = verVersion(ctx)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		return 1
	}
	return codigo
}
