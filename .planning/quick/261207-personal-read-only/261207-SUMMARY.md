# Perfil de leitura do WhatsApp MCP pessoal

Implementado perfil explícito que registra quatro consultas locais, sem alterar o catálogo padrão. O teste de protocolo com dados fictícios confirmou consulta e rejeição de uma chamada direta de envio. O ambiente de teste na VM validou os 45 testes da versão base, sem conectar uma conta.

Publicação pessoal, OAuth, escopo por conversa, revisão cruzada e pareamento permanecem pendentes. A recuperação da atualização antiga do Hermes não faz parte deste trabalho.

O smoke na VM consultou uma conversa fictícia via Streamable HTTP e confirmou a rejeição de envio. Os templates systemd em `ops/personal` separam a bridge (REST local com credencial obrigatória) do MCP (socket Unix restrito). A unidade do MCP deve ser acessada pelo proxy autenticado com permissão no diretório do socket. Os templates ainda precisam entrar no pipeline isolado; nenhum serviço foi ativado.

O protótipo de OAuth usa a biblioteca oficial da Cloudflare e só responde com uma mensagem fictícia. A integração do ambiente publicado com a VM e a verificação de revogação entre regiões continuam pendentes.
