// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { DocCategory } from "./types"

export const portalDesenvolvedorCategory: DocCategory = {
  slug: "portal-desenvolvedor",
  title: "Portal do Desenvolvedor",
  description:
    "Publique APIs no Portal do Desenvolvedor, para que desenvolvedores as descubram, testem e assinem com um plano.",
  icon: "Globe",
  articles: [
    {
      slug: "visao-geral-portal",
      title: "Visão Geral do Portal",
      description:
        "O que é o Portal do Desenvolvedor, quem o acessa e o que ele oferece.",
      icon: "Info",
      tags: ["portal", "desenvolvedor", "catálogo"],
      content: [
        {
          id: "o-que-e-portal",
          title: "O que é o Portal do Desenvolvedor",
          body: `O Portal do Desenvolvedor é uma aplicação web separada do console. O console é usado por quem **gerencia** o API Gateway; o portal, por quem **consome** as APIs.

No portal, o desenvolvedor:

- Encontra as APIs publicadas no catálogo e lê a documentação delas.
- Cria a própria conta.
- Pede uma assinatura de uma API, escolhendo um dos planos que ela oferece.
- Gera a chave da assinatura depois que um administrador a aprova.

O portal pode ficar num endereço próprio (ex: \`developers.suaempresa.com\`).`,
        },
        {
          id: "publico-alvo",
          title: "Quem Acessa o Portal",
          body: `- **Visitante** — sem conta, vê o catálogo, os detalhes das APIs, os planos e a documentação. Para assinar, o portal pede que ele entre.
- **Desenvolvedor** — a conta criada no portal recebe o papel \`developer\`, com as permissões \`portal:read\` e \`portal:subscribe\`.

As páginas da própria conta exigem \`portal:read\`. Pedir uma assinatura e gerar ou girar uma chave exigem também \`portal:subscribe\`. Um usuário do console só usa essas páginas se o papel dele tiver essas permissões.`,
        },
        {
          id: "funcionalidades-principais",
          title: "Funcionalidades Principais",
          body: `- **Catálogo de APIs** — busca por nome ou descrição e filtro por categoria. Lista as APIs visíveis no portal com ciclo de vida \`active\`.
- **Detalhes da API** — nome, versão, descrição, categorias e os planos oferecidos, com os limites de cada um.
- **Documentação** — gerada a partir da especificação OpenAPI da API, com os endpoints agrupados pela primeira tag. A opção **Mostrar Try-It** envia uma requisição do próprio navegador para o primeiro endereço de \`servers\` da especificação, com a chave informada no header \`apikey\`.
- **Painel** — quantas assinaturas ativas e chaves o desenvolvedor tem.
- **Assinaturas** — a API, o plano, o estado de cada pedido e um atalho para a página de chaves.
- **Chaves** — gerar ou girar a chave de cada assinatura ativa.
- **Configurações** — o nome e o e-mail da conta.

> **Nota:** O portal não tem métricas de uso nem aplicações criadas pelo desenvolvedor. A aprovação permite que o desenvolvedor gere uma chave própria para aquela assinatura.`,
        },
      ],
    },
    {
      slug: "publicando-apis",
      title: "Publicando APIs no Portal",
      description:
        "Como tornar uma API visível no portal, anexar a especificação OpenAPI e escolher os planos oferecidos.",
      icon: "Upload",
      tags: ["publicação", "openapi", "documentação", "planos"],
      content: [
        {
          id: "publicar-api",
          title: "Como Publicar uma API no Portal",
          body: `1. Em **APIs**, abra a API e escolha **Portal**.
2. Em **Configurações do Portal do Desenvolvedor**, ative **Visível no Portal do Desenvolvedor**.
3. Informe as **categorias**, usadas pelo filtro do catálogo.
4. Anexe a especificação OpenAPI (veja abaixo).
5. Em **Planos oferecidos**, selecione os planos na ordem em que os desenvolvedores devem vê-los.
6. Salve.

O diálogo carrega as configurações com \`apis:read\` e lista os planos com \`consumers:read\`. Salvar exige \`apis:write\`.

O catálogo lista a API enquanto ela estiver visível e com ciclo de vida \`active\`. A versão exibida é a da própria API.

> **Nota:** Publicar no portal não muda o comportamento da API no gateway. A API continua aceitando o que as rotas dela aceitam.`,
        },
        {
          id: "documentacao-openapi",
          title: "Especificação OpenAPI",
          body: `No diálogo **Portal**, cole a especificação ou carregue um arquivo. O portal monta a documentação a partir dela.

- Use **OpenAPI 3 em JSON**: o portal só interpreta especificações em JSON.
- A documentação lista os endpoints, os parâmetros e os schemas de request e response.
- O **Try-It** chama o primeiro endereço de \`servers\`. Confira que esse endereço é o do API Gateway e que ele aceita chamadas do navegador do desenvolvedor.

Para atualizar a documentação, salve a nova versão da especificação no mesmo diálogo.`,
        },
        {
          id: "planos-oferecidos",
          title: "Planos Oferecidos",
          body: `Sem um plano oferecido, ninguém consegue assinar a API.

- Cada plano escolhido precisa existir em todos os ambientes onde a API está publicada, ou no ambiente padrão antes da primeira publicação. O diálogo marca os planos que faltam no ambiente atual.
- O portal lê os detalhes dos planos no ambiente padrão, se a API estiver publicada nele ou ainda não tiver publicações. Caso contrário, usa o primeiro ambiente de publicação pela ordem dos UUIDs. Mantenha as políticas iguais em todos os ambientes.
- Tirar um plano da oferta impede novos pedidos dele. As assinaturas ativas continuam. Para aprovar um pedido pendente ou reativar uma assinatura suspensa, a API precisa voltar a oferecer o plano.

Veja **Planos de Consumo** para entender como os limites são contados.`,
        },
      ],
    },
    {
      slug: "self-service",
      title: "Contas, Assinaturas e Chaves",
      description:
        "Cadastro de desenvolvedores, aprovação de assinaturas e chaves de API do portal.",
      icon: "UserPlus",
      tags: ["self-service", "consumidores", "subscrições", "assinaturas", "chaves"],
      content: [
        {
          id: "registro-consumidores",
          title: "Cadastro de Desenvolvedores",
          body: `Qualquer visitante pode criar uma conta em **Criar conta**:

| Campo | Regra |
|-------|-------|
| Usuário | Obrigatório, de 3 a 50 caracteres |
| E-mail | Obrigatório e válido, até 255 caracteres |
| Senha | Obrigatória, com pelo menos 8 caracteres |
| Nome completo | Obrigatório no formulário, até 255 caracteres |

A conta fica ativa na hora, com o papel \`developer\`. O portal tenta iniciar a sessão em seguida. Se necessário, entre com o usuário e a senha cadastrados. O cadastro dispensa verificação de e-mail e aprovação.

Um administrador pode desativar a conta em **Configurações > Usuários**.`,
        },
        {
          id: "subscricoes",
          title: "Assinaturas",
          body: `O desenvolvedor abre a API no catálogo, escolhe **Assinar** num plano e confirma. A aprovação é manual: todo pedido começa \`pending\`.

| Estado | Significado |
|--------|-------------|
| \`pending\` | Esperando um administrador |
| \`active\` | Aprovada: o desenvolvedor pode gerar a chave |
| \`suspended\` | Parada temporariamente; pode ser reativada |
| \`revoked\` | Encerrada, ou recusada enquanto pendente; não pode ser reativada |

Os administradores aprovam, recusam, suspendem, reativam e revogam em **APIs > (a API) > Assinantes**. Listar exige \`consumers:read\`; as demais ações, \`consumers:write\`.

Uma assinatura \`pending\`, \`active\` ou \`suspended\` impede o mesmo desenvolvedor de pedir outro plano da mesma API. O desenvolvedor não cancela nem troca de plano no portal: para mudar de plano, o administrador recusa o pedido pendente ou revoga a assinatura, e o desenvolvedor pede o novo plano.`,
        },
        {
          id: "gerenciamento-chaves",
          title: "Chaves de API",
          body: `Em **Chaves de API**, o desenvolvedor escolhe **Gerar chave** numa assinatura ativa e confirma.

- O portal mostra a chave uma única vez. O backend guarda uma cópia selada. A configuração do gateway contém a chave em texto legível.
- A chave vai no header \`apikey\`, a menos que a API indique outro.
- **Rotacionar chave** gera uma chave nova. A anterior deixa de valer à medida que cada ambiente recebe a nova.
- A chamada precisa passar por \`key-auth\` para o gateway reconhecer a chave. Assinar não configura a autenticação.

\`\`\`
curl https://api.exemplo.com/v1/produtos \\
  -H "apikey: sua-chave-aqui"
\`\`\`

Ao gerar a chave, o backend configura um consumer próprio da assinatura (\`dev-<id da assinatura>\`) com o plano escolhido em cada ambiente onde a API está publicada. Se não houver publicação, a chave fica guardada para a implantação. Quando o gateway identifica esse consumer em uma rota de outra API, responde com 403.

| Evento | Efeito na chave |
|--------|-----------------|
| Assinatura suspensa | Os consumers saem. Se a chave foi emitida e continua guardada, a reativação volta a usá-la |
| Assinatura revogada | A chave é apagada |
| Conta desativada | As assinaturas ativas ficam \`suspended\` e as chaves são apagadas |

> **Atenção:** Chaves de API não devem ficar em código público, repositórios ou aplicações que rodam no navegador.`,
        },
      ],
    },
  ],
}
