# runner-deck

Une petite fenêtre pour lancer des runners GitHub Actions self-hosted sur ta machine et les rattacher à un dépôt ou une organisation.

Chaque runner est un conteneur Docker Linux basé sur l'image `myoung34/github-runner`. Il a son propre Docker : `docker build`, buildx, `services:` et `container:` fonctionnent dans les jobs.

## Prérequis

- Docker Desktop démarré, avec assez de RAM (Settings > Resources) : compte 3 à 4 Go par runner
- [GitHub CLI](https://cli.github.com) connecté : `gh auth login -s admin:org`
  (`admin:org` ne sert qu'aux runners d'organisation)
- Edge ou Chrome pour la fenêtre
- Go, seulement pour compiler

## Compiler et lancer

```powershell
go build -ldflags "-H windowsgui" -o runner-deck.exe .
.\runner-deck.exe
```

Choisis une cible, clique sur **Lancer**, puis dans ton workflow :

```yaml
jobs:
  build:
    runs-on: self-hosted
```

Fermer la fenêtre n'arrête pas les runners. Ils redémarrent avec Docker tant que tu ne les as pas arrêtés.

## PC seulement

La fenêtre liste aussi les runners externes (serveurs, autres machines). GitHub ne permet pas de les désactiver à distance : la case **PC seulement** envoie donc les jobs vers ce PC en posant la variable `RUNNER_DECK` sur les dépôts dont un workflow l'utilise, sur la branche par défaut :

```yaml
    runs-on: ${{ vars.RUNNER_DECK || 'self-hosted' }}
```

- La variable n'est posée que si un runner de ce PC est en ligne. Elle est retirée à la fermeture de la fenêtre et reposée au lancement suivant.
- Un job qui doit rester sur un serveur garde un label à lui : `runs-on: [self-hosted, vps]`.
- Si le PC s'éteint brutalement, la variable reste en place et les jobs attendent. Relance runner-deck, ou supprime-la : `gh variable delete RUNNER_DECK -R propriétaire/dépôt`.

## Sécurité

- **Conteneurs privilégiés :** le Docker de chaque runner exige `--privileged`. Les jobs ne voient pas tes autres conteneurs, mais un job malveillant pourrait sortir du sien. N'y exécute que du code de confiance.
- **Dépôts publics :** une pull request venue d'un fork peut exécuter du code sur ton runner. Préfère les dépôts privés, ou exige une approbation pour tous les contributeurs externes.
- Le jeton GitHub est lu depuis `gh` à chaque appel, jamais enregistré par runner-deck.
- L'interface n'écoute que sur `127.0.0.1` et exige un jeton de session.

## Limites

- Runners Linux uniquement, pas de jobs Windows.
- Chaque runner garde ses propres images Docker : compte plusieurs Go de disque par runner. Le supprimer les efface.
- Un runner garde ses fichiers d'un job à l'autre.

## Licence

[GNU AGPL v3](LICENSE)
