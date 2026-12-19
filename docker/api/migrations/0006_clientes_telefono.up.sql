-- El teléfono va en su propia tabla: es opcional y un cliente puede no tenerlo.
-- `clientes` no cambia.
CREATE TABLE clientes_telefono (
  cliente_id BIGINT PRIMARY KEY,
  telefono   TEXT NOT NULL
);
