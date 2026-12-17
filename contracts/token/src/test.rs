#![cfg(test)]

use soroban_sdk::{testutils::Address as _, Address, Env, String};

use crate::{Token, TokenClient};

fn setup<'a>(env: &Env) -> (Address, TokenClient<'a>, Address) {
    let admin = Address::generate(env);
    let contract_id = env.register(Token, ());
    let client = TokenClient::new(env, &contract_id);
    client.initialize(&admin, &7, &String::from_str(env, "Trident Reference Token"), &String::from_str(env, "TRT"));
    (admin, client, contract_id)
}

#[test]
fn mint_and_transfer_update_balances() {
    let env = Env::default();
    env.mock_all_auths();

    let (admin, client, _) = setup(&env);
    let alice = Address::generate(&env);
    let bob = Address::generate(&env);

    client.mint(&alice, &1_000);
    assert_eq!(client.balance(&alice), 1_000);
    assert_eq!(client.admin(), admin);

    client.transfer(&alice, &bob, &400);
    assert_eq!(client.balance(&alice), 600);
    assert_eq!(client.balance(&bob), 400);
}

#[test]
fn approve_then_transfer_from_spends_allowance() {
    let env = Env::default();
    env.mock_all_auths();

    let (_, client, _) = setup(&env);
    let alice = Address::generate(&env);
    let bob = Address::generate(&env);
    let spender = Address::generate(&env);

    client.mint(&alice, &500);
    client.approve(&alice, &spender, &200, &(env.ledger().sequence() + 100));
    assert_eq!(client.allowance(&alice, &spender), 200);

    client.transfer_from(&spender, &alice, &bob, &150);
    assert_eq!(client.balance(&alice), 350);
    assert_eq!(client.balance(&bob), 150);
    assert_eq!(client.allowance(&alice, &spender), 50);
}

#[test]
fn burn_reduces_balance() {
    let env = Env::default();
    env.mock_all_auths();

    let (_, client, _) = setup(&env);
    let alice = Address::generate(&env);

    client.mint(&alice, &300);
    client.burn(&alice, &100);
    assert_eq!(client.balance(&alice), 200);
}

#[test]
fn metadata_round_trips() {
    let env = Env::default();
    env.mock_all_auths();

    let (_, client, _) = setup(&env);
    assert_eq!(client.decimals(), 7);
    assert_eq!(client.name(), String::from_str(&env, "Trident Reference Token"));
    assert_eq!(client.symbol(), String::from_str(&env, "TRT"));
}

// The events must keep the exact layout the pre-#[contractevent] code emitted
// with `env.events().publish(topics, data)`: the expected values below are
// built in that old tuple form, so any change to topics or data fails here.
mod events {
    use soroban_sdk::{
        testutils::Address as _, testutils::Events as _, vec, Address, Env, IntoVal, Symbol,
    };

    use super::setup;

    #[test]
    fn mint_event_layout_is_unchanged() {
        let env = Env::default();
        env.mock_all_auths();
        let (admin, client, id) = setup(&env);
        let alice = Address::generate(&env);

        client.mint(&alice, &1_000);
        assert_eq!(
            env.events().all().filter_by_contract(&id),
            vec![
                &env,
                (
                    id.clone(),
                    (Symbol::new(&env, "mint"), admin, alice).into_val(&env),
                    1_000_i128.into_val(&env),
                ),
            ]
        );
    }

    #[test]
    fn approve_event_layout_is_unchanged() {
        let env = Env::default();
        env.mock_all_auths();
        let (_, client, id) = setup(&env);
        let alice = Address::generate(&env);
        let bob = Address::generate(&env);

        client.approve(&alice, &bob, &250, &1_000);
        assert_eq!(
            env.events().all().filter_by_contract(&id),
            vec![
                &env,
                (
                    id.clone(),
                    (Symbol::new(&env, "approve"), alice, bob).into_val(&env),
                    (250_i128, 1_000_u32).into_val(&env),
                ),
            ]
        );
    }

    #[test]
    fn transfer_and_transfer_from_event_layout_is_unchanged() {
        let env = Env::default();
        env.mock_all_auths();
        let (_, client, id) = setup(&env);
        let alice = Address::generate(&env);
        let bob = Address::generate(&env);
        client.mint(&alice, &1_000);

        client.transfer(&alice, &bob, &400);
        let expected = vec![
            &env,
            (
                id.clone(),
                (Symbol::new(&env, "transfer"), alice.clone(), bob.clone()).into_val(&env),
                400_i128.into_val(&env),
            ),
        ];
        assert_eq!(env.events().all().filter_by_contract(&id), expected);

        client.approve(&alice, &bob, &400, &1_000);
        client.transfer_from(&bob, &alice, &bob, &400);
        assert_eq!(env.events().all().filter_by_contract(&id), expected);
    }

    #[test]
    fn burn_and_burn_from_event_layout_is_unchanged() {
        let env = Env::default();
        env.mock_all_auths();
        let (_, client, id) = setup(&env);
        let alice = Address::generate(&env);
        let bob = Address::generate(&env);
        client.mint(&alice, &1_000);

        client.burn(&alice, &100);
        let expected = vec![
            &env,
            (
                id.clone(),
                (Symbol::new(&env, "burn"), alice.clone()).into_val(&env),
                100_i128.into_val(&env),
            ),
        ];
        assert_eq!(env.events().all().filter_by_contract(&id), expected);

        client.approve(&alice, &bob, &100, &1_000);
        client.burn_from(&bob, &alice, &100);
        assert_eq!(env.events().all().filter_by_contract(&id), expected);
    }
}
