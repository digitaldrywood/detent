package eventbroker

import (
	"errors"
	"testing"
)

func TestConversationBrokerNotifiesSubscribersOnce(t *testing.T) {
	broker := New("wait")
	first, cancelFirst := broker.Subscribe("conv_a")
	defer cancelFirst()
	other, cancelOther := broker.Subscribe("conv_b")
	defer cancelOther()

	broker.Notify("conv_a")
	broker.Notify("conv_a")
	select {
	case <-first.wake:
	default:
		t.Fatal("expected a wake signal for conv_a")
	}
	select {
	case <-first.wake:
		t.Fatal("wake signals must coalesce to one pending signal")
	default:
	}
	select {
	case <-other.wake:
		t.Fatal("conv_b must not be woken by conv_a events")
	default:
	}
}

func TestConversationBrokerCancelAndClose(t *testing.T) {
	broker := New("wait")
	subscription, cancel := broker.Subscribe("conv_a")
	cancel()
	select {
	case <-subscription.closed:
	default:
		t.Fatal("cancel must close the subscription")
	}
	if len(broker.subscribers) != 0 {
		t.Fatalf("expected no subscribers after cancel, got %d", len(broker.subscribers))
	}
	broker.Notify("conv_a")

	live, cancelLive := broker.Subscribe("conv_a")
	defer cancelLive()
	broker.CloseAll()
	select {
	case <-live.closed:
	default:
		t.Fatal("closeAll must close live subscriptions")
	}
	late, cancelLate := broker.Subscribe("conv_a")
	defer cancelLate()
	select {
	case <-late.closed:
	default:
		t.Fatal("subscribing after close must return a closed subscription")
	}
}

func TestBrokerSubscribeBoundedEnforcesPerPrincipalKeyAndOrgLimits(t *testing.T) {
	broker := New("bounded")
	limits := Limits{
		MaxPerPrincipal:    2,
		MaxPerKey:          3,
		MaxPerOrganization: 4,
	}

	aliceScope := Scope{Organization: "org_a", Principal: "alice"}
	bobScope := Scope{Organization: "org_a", Principal: "bob"}
	carolScope := Scope{Organization: "org_a", Principal: "carol"}
	otherOrgScope := Scope{Organization: "org_b", Principal: "dave"}

	_, cancelAlice1, err := broker.SubscribeBounded("conv_1", aliceScope, limits)
	if err != nil {
		t.Fatalf("alice first subscribe: %v", err)
	}
	_, cancelAlice2, err := broker.SubscribeBounded("conv_1", aliceScope, limits)
	if err != nil {
		t.Fatalf("alice second subscribe: %v", err)
	}
	defer cancelAlice2()

	if _, _, err := broker.SubscribeBounded("conv_1", aliceScope, limits); !errors.Is(err, ErrSubscriptionLimit) {
		t.Fatalf("alice third subscribe on conv_1 err = %v, want %v", err, ErrSubscriptionLimit)
	}
	if _, _, err := broker.SubscribeBounded("conv_2", aliceScope, limits); !errors.Is(err, ErrSubscriptionLimit) {
		t.Fatalf("alice third subscribe across conversations err = %v, want %v", err, ErrSubscriptionLimit)
	}

	_, cancelBob1, err := broker.SubscribeBounded("conv_1", bobScope, limits)
	if err != nil {
		t.Fatalf("bob first subscribe on conv_1: %v", err)
	}
	defer cancelBob1()

	if _, _, err := broker.SubscribeBounded("conv_1", bobScope, limits); !errors.Is(err, ErrSubscriptionLimit) {
		t.Fatalf("bob second subscribe exceeding per-key limit err = %v, want %v", err, ErrSubscriptionLimit)
	}

	_, cancelBob2, err := broker.SubscribeBounded("conv_2", bobScope, limits)
	if err != nil {
		t.Fatalf("bob subscribe on conv_2: %v", err)
	}
	defer cancelBob2()

	if _, _, err := broker.SubscribeBounded("conv_2", carolScope, limits); !errors.Is(err, ErrSubscriptionLimit) {
		t.Fatalf("carol subscribe exceeding per-org limit err = %v, want %v", err, ErrSubscriptionLimit)
	}

	_, cancelDave1, err := broker.SubscribeBounded("conv_3", otherOrgScope, limits)
	if err != nil {
		t.Fatalf("dave subscribe in org_b: %v", err)
	}
	defer cancelDave1()

	cancelAlice1()
	cancelAlice1()

	_, cancelAlice3, err := broker.SubscribeBounded("conv_1", aliceScope, limits)
	if err != nil {
		t.Fatalf("alice subscribe after cancel: %v", err)
	}
	defer cancelAlice3()

	if broker.Subscribers("conv_1") != 3 {
		t.Fatalf("conv_1 subscribers = %d, want 3", broker.Subscribers("conv_1"))
	}
}

func TestBrokerSubscribeBoundedEmptyIdentityCannotBypassAndCloseAllResets(t *testing.T) {
	broker := New("bounded-empty")
	limits := Limits{MaxPerPrincipal: 1, MaxPerKey: 4, MaxPerOrganization: 2}

	_, cancelEmpty, err := broker.SubscribeBounded("conv_1", Scope{}, limits)
	if err != nil {
		t.Fatalf("first empty scope subscribe: %v", err)
	}
	if _, _, err := broker.SubscribeBounded("conv_2", Scope{}, limits); !errors.Is(err, ErrSubscriptionLimit) {
		t.Fatalf("second empty scope subscribe err = %v, want %v", err, ErrSubscriptionLimit)
	}

	broker.CloseAll()
	cancelEmpty()
	if len(broker.byPrincipal) != 0 || len(broker.byOrg) != 0 || len(broker.subscribers) != 0 {
		t.Fatalf("expected empty broker maps after CloseAll, got subscribers=%d principals=%d orgs=%d", len(broker.subscribers), len(broker.byPrincipal), len(broker.byOrg))
	}

	late, cancelLate, err := broker.SubscribeBounded("conv_1", Scope{Organization: "org_a", Principal: "alice"}, limits)
	if err != nil {
		t.Fatalf("subscribe after CloseAll err = %v, want nil", err)
	}
	defer cancelLate()
	select {
	case <-late.Closed():
	default:
		t.Fatal("subscribe after CloseAll must return a closed subscription")
	}
}
