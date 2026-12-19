-- Los clientes, con el correo tal cual lo escribieron: mayúsculas y espacios
-- incluidos. De ahí sale el cambio de 0007.
CREATE TABLE clientes (
  id        BIGSERIAL PRIMARY KEY,
  email     TEXT NOT NULL,
  creado_en TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO clientes (email) VALUES
  ('ana@ejemplo.com'),
  ('  Bruno@Ejemplo.com'),
  ('CARLA@ejemplo.com ');
