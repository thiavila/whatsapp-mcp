# Perfil de leitura do WhatsApp MCP pessoal

Implementado perfil explícito que registra quatro consultas locais, sem alterar o catálogo padrão. O teste de protocolo com dados fictícios confirmou consulta e rejeição de uma chamada direta de envio. O ambiente de teste na VM validou os 45 testes da versão base, sem conectar uma conta.

Publicação pessoal, OAuth, escopo por conversa, revisão cruzada e pareamento permanecem pendentes. A recuperação da atualização antiga do Hermes não faz parte deste trabalho.

O smoke na VM consultou uma conversa fictícia via Streamable HTTP e confirmou a rejeição de envio. Os templates systemd em `ops/personal` separam a bridge (REST local com credencial obrigatória) do MCP (socket Unix restrito). A unidade do MCP deve ser acessada pelo proxy autenticado com permissão no diretório do socket. Os templates ainda precisam entrar no pipeline isolado; nenhum serviço foi ativado.

O protótipo de OAuth usa a biblioteca oficial da Cloudflare e só responde com uma mensagem fictícia. A integração do ambiente publicado com a VM e a verificação de revogação entre regiões continuam pendentes.

A revisão Fable 5.2 do commit e73675f apontou a construção incorreta do erro de revogação OAuth e a falta de separação entre usuários do leitor e da bridge. A revisão não executou comandos. O fluxo agora retorna invalid_grant, usa chaves distintas para consentimento e administração, isola o leitor em AF_UNIX, separa o diretório de histórico no Go e lê o histórico em modo SQLite somente leitura. O teste de permissões na VM autenticou as identidades do SO contra um WAL fictício ativo. O pipeline do OAuth fictício foi preparado para o ambiente personal-mcp-staging. O túnel privado ainda não existe: a credencial DNS/Pages recebeu HTTP 403 ao tentar criá-lo.

A origem pessoal foi reaproveitada numa branch baseada no fixture integrado.
WhatsApp nega consultas quando a lista de conversas está vazia, e Telegram
registra só três operações de leitura com política explícita de conversas.
O acesso usa dois Workers, dois serviços VPC privados no túnel da Avila Ventures
e proxies autenticados para sockets Unix. Testes usam apenas mensagens fictícias.
