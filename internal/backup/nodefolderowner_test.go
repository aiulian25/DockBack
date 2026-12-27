package backup

import "testing"

const ownerNamedForTheMachine = "1001:1001"

// The owner the operator names for a machine comes before a pin, a recorded
// owner and declared ids, and no container is read for it.
func TestTheOwnerNamedForAMachineComesBeforeEveryOtherAnswer(t *testing.T) {
	engine := synthEngine(t)
	daemon := &daemonOfTheShop{environments: map[string][]string{
		containerOfItsApplication: declaring(t, declaredByTheApplication),
	}}
	application := shopService{service: applicationOfTheShop, container: containerOfItsApplication, folderOwner: recordedForTheFolder}.backedUp(t, engine)
	if err := engine.SetRestoreOwnership(nodeOfTheShop, containerOfItsApplication, pinnedForTheApplication); err != nil {
		t.Fatal(err)
	}
	if err := engine.SetNodeFolderOwner(nodeOfTheShop, " "+ownerNamedForTheMachine+" "); err != nil {
		t.Fatal(err)
	}

	owner := ownerOfTheShopsFolder(t, engine, daemon, application)

	if owner != ownerNamedForTheMachine {
		t.Errorf("the folder goes to %q, want the owner named for the machine, %s", owner, ownerNamedForTheMachine)
	}
	if asked := daemon.wasAsked(); len(asked) != 0 {
		t.Errorf("a container was read although the answer was there: %v", asked)
	}
}

func TestAnOwnerThatIsNotTwoNumbersIsRefusedAndAnEmptyOneForgets(t *testing.T) {
	engine := synthEngine(t)
	if err := engine.SetNodeFolderOwner(nodeOfTheShop, "operator:operator"); err == nil {
		t.Error("a named owner was accepted, want numbers only")
	}
	if err := engine.SetNodeFolderOwner(nodeOfTheShop, ownerNamedForTheMachine); err != nil {
		t.Fatal(err)
	}
	if err := engine.SetNodeFolderOwner(nodeOfTheShop, ""); err != nil {
		t.Fatal(err)
	}
	if owner := engine.NodeFolderOwner(nodeOfTheShop); owner != "" {
		t.Errorf("the owner is still %q after it was forgotten", owner)
	}
}
