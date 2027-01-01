# Journal des modifications

[English](CHANGELOG.md)

Les changements notables de Pinson sont listés ici. Les versions suivent le
[versionnage sémantique](https://semver.org/lang/fr/) ; le format s'inspire de
[Keep a Changelog](https://keepachangelog.com/fr/).

## [Non publié]

## [0.4.2] - 2027-01-01

### Corrigé

- Sous Windows, le menu de l'icône près de l'horloge ne s'ouvre plus en partie derrière la barre des
  tâches.
- Les messages arrivent plus vite dans les conversations où Meta signale un changement sans envoyer le
  message. Ils pouvaient mettre jusqu'à 15 minutes à s'afficher.
- Quand Meta ferme le flux des messages alors que la connexion reste ouverte, Pinson le rouvre aussitôt.

## [0.4.1] - 2026-12-28

### Modifié

- La démo (`--demo`) suit la langue de l'app : ses conversations fictives existent aussi en anglais.
- Les textes de l'app ont été relus, en français comme en anglais : même vouvoiement partout, heures
  en AM/PM dans le menu d'envoi programmé en anglais.

### Corrigé

- Des messages pouvaient manquer durablement à la fin d'une conversation de groupe. Pinson ne
  regardait que le haut de la liste des conversations pour savoir ce qu'il avait manqué ; il la relit
  maintenant jusqu'à son dernier passage.
- Ouvrir une conversation ou utiliser « Resynchroniser » redemande ses derniers messages à Messenger,
  même si rien n'en annonçait de nouveaux. Si une demande reste sans réponse, Pinson la formule
  autrement, puis réessaie.
- Quand la connexion semble bonne mais ne livre plus aucun message, Pinson s'en aperçoit et se
  reconnecte.
- Un message d'abord indéchiffrable est recherché pendant une semaine, et un message n'est plus perdu
  parce qu'une de ses réactions est illisible.
- Le texte écrit à côté d'un lien était parfois masqué par l'aperçu du lien.
- Un message en cours d'envoi, ou dont l'envoi a échoué, ne disparaît plus quand sa conversation se
  recharge.
- La ligne qui annonce une nouvelle option de sondage s'affiche de nouveau.

## [0.4.0] - 2026-12-28

### Modifié

- Missive s'appelle maintenant Pinson, avec un nouveau logo. Votre session, vos réglages et vos
  messages sont conservés. L'icône épinglée à la barre des tâches garde l'ancien nom tant que vous ne
  l'épinglez pas à nouveau.
- L'installeur s'appelle maintenant `Pinson-win-Setup.exe`. Si vous avez déjà Missive, ne le lancez pas :
  la mise à jour automatique suffit.

### Ajouté

- Paramètres > Diagnostic : « Signaler un problème » copie le diagnostic et ouvre un formulaire GitHub
  prérempli, « Proposer une idée » en ouvre un autre. Rien n'est envoyé sans votre validation.

## [0.3.5] - 2026-12-27

### Ajouté

- Une notification signale les messages reçus pendant une mise en veille ou une coupure. Au-delà de
  trois conversations, une seule notification les résume.
- Un bouton « Resynchroniser » dans Paramètres > Diagnostic relit la liste et les conversations
  affichées. Un bouton « Réessayer » apparaît en haut de la fenêtre quand la connexion est en erreur.
- Quand seules les discussions chiffrées sont coupées, un message l'indique en haut de la fenêtre.

### Corrigé

- Au réveil de l'ordinateur ou au retour du réseau, Missive se reconnecte et récupère les messages
  bien plus vite. Une connexion bloquée est remplacée au lieu de rester muette.
- Il ne reste plus de trou dans une conversation après une longue coupure, même quand beaucoup de
  messages ont été manqués ou que la récupération a été interrompue.
- Les conversations chiffrées récupèrent aussi les modifications, suppressions et réactions faites
  pendant l'absence. Un message d'abord illisible est récupéré peu après.
- Quand une conversation passe au chiffrement, ses anciens messages restent visibles.
- Un message que vous avez supprimé pour vous ne revient plus.
- Le compteur de non-lus est plus juste, y compris après une lecture ou une
  réponse sur un autre appareil.
- Une conversation ouverte n'est plus marquée comme lue quand la fenêtre est cachée ou en
  arrière-plan.
- L'aperçu dans la liste suit la modification ou la suppression du dernier message.
- Une conversation archivée qui reçoit un message revient dans la liste principale.
- Les messages envoyés gardent leur place dans la conversation. Un envoi en échec ne masque plus qui
  a vu le dernier message.
- Une conversation dont le chargement échoue se recharge d'elle-même.
- Quitter Missive ne perd plus les derniers messages reçus, et installer une mise à jour garde vos
  brouillons.

## [0.3.4] - 2026-12-12

### Corrigé

- Les messages reçus pendant que Missive était fermé ou hors connexion ne manquent plus :
  - ouvrir une conversation récupère ses messages manquants, même quand elle avait déjà été chargée
    au survol dans la liste ;
  - quand plus d'une page de messages a été manquée, Missive remonte jusqu'aux messages qu'il
    connaissait déjà au lieu de laisser un trou dans la conversation ;
  - quand la session enregistrée a expiré, Missive se reconnecte avec une session neuve au lieu
    d'échouer en silence à charger l'historique des discussions chiffrées.

## [0.3.3] - 2026-11-29

### Corrigé

- Le texte des messages se sélectionne à la souris et se copie avec Ctrl+C (Cmd+C sur macOS), aussi
  dans les conversations ouvertes dans une fenêtre à part. Un lien copié garde son adresse complète,
  même s'il est affiché raccourci.

## [0.3.2] - 2026-11-20

### Ajouté

- Les messages vocaux peuvent se lire en 1,25×, 1,5× ou 2× sans que la voix devienne aiguë. Le
  bouton de vitesse apparaît sur le vocal en cours de lecture, et la vitesse choisie est mémorisée.
- Les vidéos se lisent dans une fenêtre de Missive, avec le son, une barre de lecture et le plein écran, au lieu
  de s'ouvrir dans une autre application. Une vidéo que Missive ne sait pas décoder s'ouvre toujours
  dans le lecteur par défaut. Échap ferme la fenêtre.

## [0.3.1] - 2026-11-20

### Corrigé

- Les messages vocaux des conversations chiffrées de bout en bout se lisent dans Missive. Ils sont
  au format Opus, que le lecteur intégré ne savait pas décoder : Missive les convertit désormais au
  téléchargement.
- Les vidéos et fichiers de plus de 64 Mo s'ouvrent, jusqu'à 1 Go. Avant, leur téléchargement était
  refusé.
- Les vidéos des conversations chiffrées affichent leur miniature au lieu d'un cadre noir.

## [0.3.0] - 2026-11-19

### Ajouté

- Un message supprimé par son expéditeur reste lisible, avec « Ce message a été supprimé » au-dessus.
  Un message qui arrive déjà supprimé affiche toujours « Message retiré ». Les exports suivent la
  même règle.
- Si le bridge s'arrête de façon inattendue, Missive le relance tout seul. Après plusieurs échecs, un
  écran d'erreur propose un bouton Relancer et affiche la fin du journal technique.

### Corrigé

- Dans les conversations à deux chiffrées de bout en bout, un message supprimé ou modifié par
  l'autre personne est désormais réellement supprimé ou modifié. Avant, le changement était ignoré.
- Un bridge qui ne répond plus ne bloque plus l'app : chaque requête a désormais un délai maximal, et
  les images et avatars continuent de se charger après un incident.
- Après une longue coupure réseau, Missive continue d'essayer de se reconnecter (au plus toutes les
  5 minutes) au lieu d'abandonner après 10 essais. Les conversations chiffrées réessaient aussi.
- Une valeur inconnue dans le fichier de réglages (après un retour à une version précédente, par
  exemple) ne réinitialise plus tous les réglages : les réglages valides sont conservés et une copie
  du fichier est gardée.
- Les messages envoyés à la même milliseconde ne sont plus perdus au chargement de l'historique ancien.
- L'indicateur « en train d'écrire… » disparaît de lui-même si l'événement de fin se perd.
- Les fenêtres de conversation détachées se mettent à jour après une modification, une réaction ou
  un vote.

### Modifié

- Les médias téléchargés, miniatures et photos de profil passent dans un cache local
  (`%LOCALAPPDATA%\Missive\cache`), hors du profil itinérant. Miniatures et avatars sont plafonnés à
  500 Mo.
- Les dates et heures suivent la langue de l'interface. Le raccourci de recherche affiche ⌘K sur
  macOS.
- Les messages consécutifs d'une même personne sont regroupés quand moins de 5 minutes les séparent.
- Le bandeau du message épinglé montre un aperçu du message.
- Moins de travail disque et processeur : réglages et brouillons ne sont écrits que s'ils changent,
  jamais sur le fil de l'interface ; les conversations que vous n'avez pas ouvertes depuis un moment
  libèrent leurs anciens messages en mémoire.

## [0.2.0] - 2026-11-18

### Ajouté

- L'interface existe en anglais et en français. Elle suit la langue du système, et un réglage
  « Langue » la change sans redémarrer.
- La recherche accepte les mots-clés anglais (`from:`, `in:`, `has:`, `before:`, `after:`) en plus
  des français, dans les deux langues.
- Les exports de conversation et les messages d'erreur du bridge suivent la langue de l'app.

### Corrigé

- Les messages reçus pendant la mise en veille de l'ordinateur apparaissent dans la conversation
  ouverte, et plus seulement dans l'aperçu de la barre latérale.
- Au réveil ou après une reconnexion, les conversations récentes dont la dernière activité est postérieure
  au dernier message connu récupèrent les messages manquants.
- L'ouverture d'une conversation récupère les messages plus récents que le cache local.
- L'aperçu de la barre latérale suit le message enregistré le plus récent, même quand Meta signale
  une activité sans envoyer le message.
- La galerie de médias n'échoue plus avec « invalid type: null » sur certaines conversations.

### Modifié

- La release macOS est compilée sur des machines Intel et peut être relancée seule pour un tag
  existant.
- L'intégration continue ne compile plus les tags, déjà couverts par le workflow de release.

## [0.1.18] - 2026-11-17

Première version publique.

### Ajouté

- Client Messenger natif pour Windows et macOS : interface en Rust (GPUI) et bridge en Go basé sur
  mautrix-meta.
- Conversations chiffrées de bout en bout, avec restauration de l'historique par le code PIN
  Messenger.
- Réponses, réactions, mentions, modification et retrait, transfert, sondages, messages épinglés,
  liens enrichis, photos, vidéos, fichiers, positions, messages vocaux et emojis.
- Envoi programmé, rappels, recherche avancée, favoris, dossiers, réponses rapides, heures calmes,
  conversations prioritaires, lecture discrète, export et envoi hors connexion.
- Notifications Windows avec réponse directe, badge de non-lus, fenêtre détachable, démarrage avec
  Windows, mises à jour automatiques, thèmes clair et sombre.
- Les GIF s'animent directement dans la conversation. Les vidéos affichent une vignette avec leur
  durée et s'ouvrent dans le lecteur du système.
- Un clic sur l'avatar d'une conversation à deux ouvre le profil Facebook de la personne dans le
  navigateur par défaut.
- L'icône de Missive est intégrée à l'exécutable (barre des tâches, raccourcis).
- Après une erreur inattendue, Missive redémarre seul, au plus une fois par minute.

### Corrigé

- Se reconnecter après une déconnexion ne fait plus planter l'app. La première tentative de
  connexion n'échoue plus.
- La fenêtre de connexion est plus large, pour que les bannières de cookies de Meta tiennent.
- Le champ du code PIN Messenger accepte au plus 6 chiffres.
- Faire défiler les Paramètres, la fenêtre du code PIN, la galerie ou la visionneuse ne fait plus défiler la
  conversation derrière.
- La barre de défilement est toujours visible. Les Paramètres gardent leur bouton de fermeture en
  haut pendant que leur contenu défile.
- Ouvrir la fenêtre détachée ne fait plus planter l'app.

[Non publié]: https://github.com/Lramelot/Pinson/compare/v0.4.2...HEAD
[0.4.2]: https://github.com/Lramelot/Pinson/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/Lramelot/Pinson/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/Lramelot/Pinson/compare/v0.3.5...v0.4.0
[0.3.5]: https://github.com/Lramelot/Pinson/compare/v0.3.4...v0.3.5
[0.3.4]: https://github.com/Lramelot/Pinson/compare/v0.3.3...v0.3.4
[0.3.3]: https://github.com/Lramelot/Pinson/compare/v0.3.2...v0.3.3
[0.3.2]: https://github.com/Lramelot/Pinson/compare/v0.3.1...v0.3.2
[0.3.1]: https://github.com/Lramelot/Pinson/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/Lramelot/Pinson/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/Lramelot/Pinson/compare/v0.1.18...v0.2.0
[0.1.18]: https://github.com/Lramelot/Pinson/releases/tag/v0.1.18
