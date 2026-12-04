---
quick_id: 261204-dpo
status: pending-review
---
# Leitura de mensagens citadas do WhatsApp

- O bridge persistia o ID da citação, mas descartava chat, participante e prévia. O MCP não consultava o ID. Imagens recebidas ao vivo perdiam a legenda no armazenamento.
- Eventos ao vivo e mensagens aceitas da sincronização de histórico agora preservam os dados da citação quando recebidos. O leitor usa apenas a chave composta e os aliases PN/LID conhecidos no respectivo namespace. O download usa a chave exata da linha original. Uma prévia incorporada pode ser lida mesmo se o original estiver ausente.
- A migração é aditiva. Um leitor novo continua compatível com o esquema anterior. Uma citação antiga que só contém ID recebe o chat inferido. Prévia e legenda omitidas em registros antigos só podem ser recuperadas se houver outra cópia local ou se o WhatsApp entregar os dados novamente.
- Verificado em fixtures sintéticas no SHA 592eb900eb91d73f9cf2e24ef5dc9e38cbb346ed pelo gate completo em Linux, com Python 3.11.18, uv 0.13.5 e Go 1.26.3. Passaram Go, 47 testes MCP (incluindo stdio lendo a fixture produzida pelo bridge), 115 testes de manutenção com 1 skip de infraestrutura, 37 de cliente e 27 de autenticação. A rota real do bridge devolveu a imagem original em cache. O macOS sozinho reproduziu as falhas preexistentes dos testes de manutenção que exigem renameat2.
- Revisão independente Anthropic/Claude Pessoal pendente. O helper da skill foi acionado, mas o perfil local apresentou OAuth sem sessão renovável (zero tokens, US$ 0). Reexecutar no diff atual após autenticação.
- Entrega por PR em draft, para a coordenação acompanhar CI e integração. A alteração em messages.db encontra a trava contra migrações no executor VM. A promoção depende de um procedimento oficial que aceite e valide a migração e que preserve a trava geral. A validação em runtime operacional vem depois da promoção.
