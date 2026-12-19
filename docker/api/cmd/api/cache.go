package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Cache es un cliente Redis diminuto: GET, SET, INCR y PING, con el protocolo
// escrito a mano (son cuarenta líneas) para no arrastrar otra dependencia.
// Una conexión por orden: para lo que hace la tienda, sobra.
type Cache struct {
	Direccion string
	Espera    time.Duration
}

func (c *Cache) mandar(partes ...string) (string, error) {
	conn, err := net.DialTimeout("tcp", c.Direccion, c.Espera)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(c.Espera))

	var orden strings.Builder
	fmt.Fprintf(&orden, "*%d\r\n", len(partes))
	for _, p := range partes {
		fmt.Fprintf(&orden, "$%d\r\n%s\r\n", len(p), p)
	}
	if _, err := io.WriteString(conn, orden.String()); err != nil {
		return "", err
	}
	return leer(bufio.NewReader(conn))
}

// errNulo es la respuesta `$-1`: la clave no existe.
var errNulo = errors.New("redis: la clave no existe")

func leer(r *bufio.Reader) (string, error) {
	linea, err := r.ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("respuesta vacía de Redis: %w", err)
	}
	linea = strings.TrimRight(linea, "\r\n")
	if linea == "" {
		return "", errors.New("respuesta vacía de Redis")
	}
	marca, resto := linea[0], linea[1:]
	switch marca {
	case '+', ':':
		return resto, nil
	case '-':
		return "", errors.New(resto)
	case '$':
		n, err := strconv.Atoi(resto)
		if err != nil {
			return "", fmt.Errorf("respuesta inesperada: %q", linea)
		}
		if n == -1 {
			return "", errNulo
		}
		dato := make([]byte, n+2) // y el \r\n del final
		if _, err := io.ReadFull(r, dato); err != nil {
			return "", err
		}
		return string(dato[:n]), nil
	}
	return "", fmt.Errorf("respuesta inesperada: %q", linea)
}

func (c *Cache) Get(clave string) (string, error) {
	return c.mandar("GET", clave)
}

func (c *Cache) Set(clave, valor string, segundos int) error {
	_, err := c.mandar("SET", clave, valor, "EX", strconv.Itoa(segundos))
	return err
}

func (c *Cache) Incr(clave string) (int64, error) {
	r, err := c.mandar("INCR", clave)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(r, 10, 64)
}

func (c *Cache) Ping() error {
	r, err := c.mandar("PING")
	if err == nil && r != "PONG" {
		err = fmt.Errorf("PING devolvió %q", r)
	}
	return err
}
