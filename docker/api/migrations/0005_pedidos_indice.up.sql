-- migrate:no-transaction
-- CREATE INDEX CONCURRENTLY no bloquea la tabla, y por eso mismo no admite
-- transacción: la herramienta la aplica fuera y marca `dirty` mientras dura.
CREATE INDEX CONCURRENTLY pedidos_cliente_id ON pedidos (cliente_id);
