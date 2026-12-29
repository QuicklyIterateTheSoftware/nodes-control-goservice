package containers

import "github.com/google/uuid"

// What is made in a swarm for its services, for MadeID.
const (
	MadeNetwork = "network"
	MadeSecret  = "secret"
)

// MadeID is what the label qits.nodes.id of a network or a secret says that an agent made in a swarm: the same on each manager, and no other name has it. So a label that somebody has copied
// is told apart.
func MadeID(swarm, kind, name string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("qits.nodes/"+swarm+"/"+kind+"/"+name)).String()
}
