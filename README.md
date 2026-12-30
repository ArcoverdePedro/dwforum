# dwforum

Fórum minimalista para rodar como **serviço onion (Tor)**, feito para quase não precisar de manutenção.

- **Zero JavaScript**: funciona no Tor Browser no nível de segurança "Safest". A CSP bloqueia qualquer script.
- **Nenhuma requisição externa**: sem CDN, fontes ou analytics. Nenhum IP é registrado (atrás do Tor eles nem existem).
- **O container do fórum não tem rede** (`network_mode: none`). O Tor fala com ele por um socket Unix, então mesmo um bug no app não consegue vazar o IP do servidor.
- **Feito para a latência do Tor** (cada ida e volta custa ~0,85 s): uma requisição por página (o CSS vem dentro dela), HTML com gzip, conexões mantidas por 120 s e "voltar" sem rede. Detalhes e a configuração do Tor em [docs/tor.md](docs/tor.md).
- Binário Go único e estático + SQLite, numa imagem distroless (sem shell), somente leitura, sem capabilities.
- Contas sem e-mail, sessões com tokens com hash, CSRF em todos os formulários, bcrypt, intervalo mínimo entre posts e limite de cadastros. Os limites de login e cadastro valem por circuito Tor (o Tor informa o ID do circuito ao fórum), então um visitante não consegue bloquear o acesso dos outros. Cada conta aceita ainda 30 senhas erradas seguidas, depois uma por segundo (mais rápido do que um circuito sozinho consegue tentar); uma senha certa zera a contagem.
- **Conversa:** citar posts (`>>12` vira link e avisa o autor), formatação simples (negrito, itálico, código, spoiler, citação), prévia, editar e apagar o próprio post, votos 👍 / 👎 / 🤔 e enquetes.
- **Navegação:** tópicos recentes, marca de não lido que leva ao primeiro post novo, link direto para a última mensagem, tópicos fixados, seções agrupadas por categoria e busca que ignora acentos.
- **Pessoas:** avisos de citação e resposta, perfil com bio e assinatura, troca da própria senha, denúncias e moderadores por seção.
- Moderação: criar/apagar seções, apagar posts/tópicos, trancar tópicos, banir (com opção de apagar todo o conteúdo do usuário).

## Subir (no servidor)

Requisitos: Linux com Docker e o plugin Compose. Em Debian/Ubuntu, ative também as atualizações automáticas do sistema (`apt install unattended-upgrades`).

### Jeito mais simples

Para experimentar ou ter um fórum pequeno. Numa pasta vazia chamada `dwforum`, salve como `docker-compose.yml` (imagens para `amd64`):

```yaml
services:
  forum:
    image: ghcr.io/arcoverdepedro/dwforum:latest
    restart: unless-stopped
    network_mode: none          # sem internet: só o Tor fala com o fórum
    environment:
      FORUM_TITLE: Meu Fórum
      SUPERUSER: admin
      SUPERPASS: troque-esta-senha   # de 10 a 72 caracteres, sem $
    volumes:
      - forum-data:/data
      - forum-sock:/run/forum

  tor:
    image: ghcr.io/arcoverdepedro/dwforum-tor:latest
    restart: unless-stopped
    depends_on:
      - forum
    volumes:
      - tor-data:/var/lib/tor   # guarda a chave do endereço .onion
      - forum-sock:/run/forum

volumes:
  forum-data:
  forum-sock:
  tor-data:
```

Troque a senha **antes** de subir: o admin é criado na primeira vez, e mudar o arquivo depois não muda a senha dele.

```sh
docker compose up -d
docker compose logs tor | grep onion             # seu endereço .onion (se não aparecer, espere e repita)
docker compose pull && docker compose up -d      # atualizar: pelo menos uma vez por mês
```

`docker compose down` para o fórum sem perder nada. **Nunca use `down -v`:** apaga os posts e a chave do `.onion`. Não há backup automático (veja [Backups](#backups-a-única-coisa-que-você-precisa-guardar)). Para um servidor de verdade, prefira uma das opções abaixo, que restringem mais os containers, limitam os logs e deixam a senha num arquivo separado.

### Com as imagens prontas

Só precisa de um arquivo; nada é compilado no servidor (imagens para `amd64`):

```sh
sudo mkdir -p /opt/dwforum && cd /opt/dwforum
sudo curl -fsSLO https://raw.githubusercontent.com/ArcoverdePedro/dwforum/main/docker-compose.yml
printf 'SUPERUSER=admin\nSUPERPASS=troque-esta-senha\n' | sudo tee .env >/dev/null && sudo chmod 600 .env && sudo nano .env
sudo docker compose pull && sudo docker compose up -d
sudo docker compose logs tor | grep onion                      # seu endereço .onion
```

São duas imagens, porque o fórum não tem rede e só o Tor fala com ele: `ghcr.io/arcoverdepedro/dwforum` e `ghcr.io/arcoverdepedro/dwforum-tor`. Baixar é anônimo, sem conta nem token. Assim não há backup automático: para tê-lo, use o clone do repositório (abaixo) com `FORUM_USE_IMAGES=true` no `.env`.

### Construindo do código

```sh
sudo git clone https://github.com/ArcoverdePedro/dwforum.git /opt/dwforum
cd /opt/dwforum
sudo cp .env.example .env && sudo nano .env               # defina SUPERUSER e SUPERPASS (admin)
sudo docker compose up -d --build                           # constrói e sobe (alguns minutos na 1ª vez)
sudo docker compose logs tor | grep onion                      # seu endereço .onion

# Rebuild diário (backup + pacotes novos do Alpine/Tor + restart). Não fala com o GitHub.
sudo cp deploy/forum-update.service deploy/forum-update.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now forum-update.timer
```

O endereço `.onion` é criado sozinho na primeira subida e aparece em destaque no log do Tor (`Forum online em: http://….onion`). Com `docker compose up --build` (sem `-d`) ele aparece direto no terminal. A chave fica no volume `tor-data`, então o endereço é o mesmo nas próximas subidas.

Pronto: o fórum já vem com a seção **Geral** e com o admin definido em `SUPERUSER`/`SUPERPASS`, criado na primeira subida. Se essa conta já existir, ela fica como está (a senha não é trocada pelo `.env`).

Sem `SUPERUSER`, crie o admin à mão: `sudo docker compose exec forum /forum -make-admin SEU_NOME` (mostra uma senha aleatória uma vez; se a conta já existe, só a promove a admin).

Pelo link **admin** no topo da página você:
- cria, edita e apaga seções, e escolhe a categoria e os moderadores de cada uma;
- vê os usuários e pode banir, desbanir, gerar uma nova senha (para quem esqueceu) ou apagar a conta com todos os posts;
- em cada tópico, apaga posts ou o tópico inteiro (com confirmação), tranca ou fixa o tópico e bane o autor.

Os **moderadores** de uma seção fazem o mesmo dentro dela, menos banir. As denúncias aparecem no link **denúncias** do topo, para eles e para os admins.

Não há, de propósito: envio de imagens (metadados identificam pessoas), "quem está online" (expõe horários de uso) nem mensagens privadas (quem administra o servidor poderia lê-las). Pelo mesmo motivo, saiba que quem tem acesso ao banco vê quem votou em quê nas enquetes.

O timer diário faz um backup e reconstrói as imagens; às segundas, do zero, para pegar as correções de segurança dos pacotes do Alpine e do Tor. Ele **não** traz código novo nem imagens base novas: os Dockerfiles fixam as bases por digest, então o `--pull` não muda nada. Isso tudo chega só quando você aplica uma atualização testada (veja [Aplicar no servidor](#aplicar-no-servidor)).

## Atualizações automáticas (CI)

O código fica num repositório **público no GitHub**, e o GitHub Actions testa e atualiza tudo sozinho. Você só entra quando algum teste falha. O que passa nos testes é juntado na branch `dev`; uma vez por mês a `dev` inteira é testada de novo e vai para a `main`, com uma release listando o que mudou. O servidor nunca fala com o GitHub sozinho: aplicar uma atualização nele continua manual.

```
Dependabot (dias úteis, 05:00 UTC; versões com 7+ dias) → PR para a dev → testes completos
   ├─ passou → merge automático na dev (qualquer tipo: Go, Docker, actions, pip, major)
   └─ falhou → tenta mais uma vez no dia seguinte; se falhar de novo, o PR fica aberto para você

todo dia, 07:17 UTC → testes completos na dev (CVEs novos, pacotes novos do Alpine)
   └─ falhou → issue "Testes da branch dev falharam" (fecha sozinha quando volta a passar)

uma vez por mês, junto com o teste diário → PR dev → main
   ├─ passou → a main avança para o commit testado + tag e release (AAAA.MM.DD.N)
   └─ falhou → o PR fica aberto; quando a dev voltar a passar, ele entra sozinho

alerta de segurança → PR direto para a main (regra do GitHub) → passou → merge na hora
mudança na main → testes → a main é trazida para a dev (se houver conflito, abre um PR para você)
```

A atualização mensal sai no primeiro dia do mês em que a `dev` tiver algo novo. Para adiantar, abra você mesmo um PR `dev → main`: ele entra quando os testes da `dev` passarem (*Actions → dev-flow → Run workflow* roda na hora). **Um PR `dev → main` aberto é sempre mesclado pela automação quando os testes passam.**

Testes completos, os mesmos em todo PR, na `dev` e na `main` (`.github/workflows/tests.yml`), em paralelo:

- `check`: `scripts/check.sh` (URLs externas, arquivos proibidos no git, `shellcheck`, `gofmt`, `go vet`, `go test -race`, `golangci-lint` com `gosec`; o hook de pre-commit roda o mesmo script);
- `audit`: `govulncheck` (vulnerabilidades conhecidas que o código de fato chama) e a configuração do próprio CI: schemas e `zizmor` (actions sem SHA fixo, injeção de script, permissões demais);
- `gitleaks`: segredos nos commits novos de cada PR e push; no histórico inteiro no teste diário da `dev`;
- `stack`: `scripts/stack-test.sh`, que constrói as duas imagens do zero, sobe a stack, confere que `forum` e `tor` ficam saudáveis, faz o que um visitante faz (cadastro, tópico, resposta) testa backup + restauração, conferindo que a conta e os posts voltaram, e roda o `deploy/update.sh` do servidor;
- `trivy (forum)` / `trivy (tor)`: vulnerabilidades HIGH/CRITICAL corrigíveis nas imagens que o `stack` construiu (nada vai para um registry).

Fora deles, o CodeQL do GitHub analisa o código Go e os workflows; os alertas aparecem na aba *Security* e não seguram merges.

As versões do Go e do `golangci-lint` do CI vêm do `Dockerfile` e de `ci/tools/Dockerfile`, então o Dependabot atualiza as duas. Os pacotes do Alpine, incluindo o Tor, não têm versão fixa: vêm a cada build do zero.

### Imagens prontas

Depois que os testes passam na `main`, o `publish.yml` envia ao registro do GitHub (`ghcr.io`) exatamente as imagens que foram testadas, sem reconstruir. Toda terça ele testa e publica de novo, para trazer pacotes novos do Alpine e do Tor. Cada publicação tem a tag `latest` e uma fixa, `AAAA.MM.DD.N`, em que `N` é 1, 2, 3... conforme as publicações do dia (em UTC). As releases usam o mesmo formato com contagem própria, então o mesmo número pode não ser o mesmo commit: o commit de cada imagem aparece no resumo da execução do `publish`.

### Segurança da automação

- **Espera de 7 dias** antes de aceitar uma versão nova, tempo em que a maioria das versões maliciosas é descoberta. Exceções: correções de segurança e imagens cuja data de publicação o registry não informa.
- **Os testes só leem.** Eles rodam código de terceiros com um token sem escrita e sem segredos. Quem escreve é o `dev-flow.yml`, que roda sempre a cópia da `main`, nunca a de um PR, e não executa o código testado.
- **Uma chave só para este repositório.** Os pushes da automação usam uma *deploy key* com escrita, guardada no environment `automation`, que só jobs da `main` conseguem ler. O `GITHUB_TOKEN` não serve: não pode alterar workflows, e o que ele envia não dispara testes. Para trocar a chave: `ci/setup-github.sh --rotate-key`.
- **PRs de estranhos** só rodam workflows depois do seu clique, e nunca são mesclados pela automação.
- **O limite disso:** testes não provam que uma dependência é honesta. Antes de aplicar no servidor, vale ler a release do mês.

### Configuração no GitHub (uma vez só)

Com o `gh` logado como dono do repositório, e depois que estes workflows estiverem na `main`:

```sh
ci/setup-github.sh
```

O script aplica tudo e pode rodar de novo sem estragar nada: só merge commits, token dos workflows só leitura (podendo abrir PRs), aprovação para PRs de fora, Dependabot, *secret scanning* com bloqueio de push, CodeQL, relato privado de vulnerabilidades, proteção da `main` e da `dev` contra exclusão e force push, e a chave da automação. A branch `dev` é criada sozinha.

Não ative *Require a pull request* nem *Require status checks* na `main` e na `dev` sem pôr *Deploy keys* na lista de bypass: a automação ficaria travada.

### Aplicar no servidor

Quando sair uma release (ou um merge de segurança na `main`):

```sh
cd /opt/dwforum && sudo git pull && sudo deploy/update.sh
```

Com as imagens prontas (`FORUM_USE_IMAGES=true` no `.env`), em vez disso:

```sh
cd /opt/dwforum && sudo deploy/update.sh pull
```

Nesse modo o timer diário só faz o backup, então as correções do Alpine e do Tor também só chegam quando você roda esse comando: rode pelo menos uma vez por mês. Se o servidor tem só o `docker-compose.yml`, use `sudo docker compose pull && sudo docker compose up -d --wait`. Para voltar a uma versão anterior, ponha `FORUM_TAG=<tag>` no `.env` e repita.

O `update.sh` faz o backup, reconstrói (ou baixa) as imagens com as versões novas e só termina com sucesso quando os containers novos ficam saudáveis e o Tor está alcançável na rede. Se a build falhar, o fórum antigo continua no ar. Se os containers novos não ficarem saudáveis, o comando falha. Para voltar à versão anterior: `sudo git checkout <tag anterior> && sudo deploy/update.sh`; depois, para voltar a seguir a `main`, use `sudo git checkout main`.

O servidor nunca fala com o GitHub sozinho: um acesso regular deixaria o IP do servidor nos registros do GitHub, ligado a este repositório. O `git pull` ou `update.sh pull` manual é a única conexão, e só quando você decide.

**Servidor instalado antes de o repositório ser público (uma vez só).** A *deploy key* do servidor não é mais necessária, e sem ela o acesso deixa de identificar a sua conta:

```sh
cd /opt/dwforum
sudo git remote set-url origin https://github.com/ArcoverdePedro/dwforum.git
sudo git config --unset core.sshCommand
sudo git pull
```

Se o servidor tinha uma deploy key, apague-a em *Settings → Deploy keys* (não a `dwforum-automation`, que é a da automação).

## Backups: a única coisa que você precisa guardar

| Volume | Conteúdo | Se perder |
|---|---|---|
| `dwforum_tor-data` | **chave privada do .onion** | o endereço do fórum muda para sempre |
| `dwforum_forum-data` | banco de dados (`forum.db`) e `backup-1.db` … `backup-7.db` (uma cópia por dia da semana, feita pelo timer) | perde usuários e posts |

Copie os dois para fora do servidor de vez em quando (criptografados). As cópias diárias guardam os últimos 7 dias: protegem contra corrupção do banco e contra um erro de moderação percebido com atraso, mas não contra a perda do disco.

```sh
sudo docker run --rm -v dwforum_tor-data:/t -v dwforum_forum-data:/f -v "$PWD":/out alpine \
  sh -c 'tar czf /out/dwforum-backup.tgz /t /f/backup-*.db'
```

## Configuração (`.env`)

| Variável | Padrão | |
|---|---|---|
| `FORUM_TITLE` | `Fórum` | nome exibido |
| `FORUM_REGISTRATION_OPEN` | `true` | `false` fecha novos cadastros |
| `FORUM_POST_BURST` | `5` | posts seguidos permitidos por usuário antes do limite (admins não têm limite) |
| `FORUM_POST_COOLDOWN` | `15` | depois da rajada, segundos para liberar cada novo post |

## Desenvolvimento

Com Go instalado (versão do `go.mod`; com `GOTOOLCHAIN=auto`, o padrão, o `go` baixa a versão certa sozinho):

```sh
go test ./...
FORUM_DB=./dev.db FORUM_ADDR=:8080 go run .      # http://localhost:8080
FORUM_DB=./dev.db go run . -make-admin chefe    # admin local
git config core.hooksPath .githooks             # pre-commit: scripts/check.sh + gitleaks
scripts/check.sh                                # o mesmo do job `check` do CI
scripts/stack-test.sh                           # sobe a stack inteira num projeto à parte e testa (Docker)
```

`scripts/check.sh` faz as checagens rápidas: URLs externas, arquivos proibidos no git (`.env`, `*.db`, chaves do Tor, backups), `shellcheck`, `gofmt`, `go vet`, `go test -race` e, se instalado, `golangci-lint`. `scripts/stack-test.sh` constrói as duas imagens do zero, sobe a stack com volumes próprios (não toca no fórum que estiver rodando) e confere que os containers ficam saudáveis, que a página abre pelo socket, que dá para se cadastrar e postar, que um backup restaurado volta ao estado certo e que o `deploy/update.sh` funciona.

Sem Go instalado:

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.27.5-alpine go test ./...
```

Um `forum.db` de qualquer versão anterior é atualizado sozinho na primeira subida, sem perder nada: contas, senhas, posts e sessões continuam valendo. A atualização só acrescenta ao banco, então a versão anterior também consegue abri-lo, se você precisar voltar.

## Cuidados operacionais

- Não rode outros serviços públicos (site normal, SSH com banner identificável etc.) no mesmo servidor sem pensar em correlação.
- O fórum mostra horários em UTC (sem indicar isso nas páginas) e não registra IPs nem user agents. Os logs do Docker guardam só erros do app e mensagens do Tor (rotacionados, máx. 10 MB).
- Se uma atualização deixar o fórum fora do ar, o timer falha: veja com `systemctl --failed` e `journalctl -u forum-update`.
- Se aparecer spam, feche os cadastros (`FORUM_REGISTRATION_OPEN=false`) ou aumente `FORUM_POST_COOLDOWN` / diminua `FORUM_POST_BURST`, e use "banir + apagar posts".
