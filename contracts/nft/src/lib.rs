//! Reference non-fungible token (issue #258).
//!
//! Deliberately small: sequential `u32` token ids, single owner per token, no
//! approvals/metadata URIs. See issue #275 for full-depth NFT work.
#![no_std]

use soroban_sdk::{
    contract, contracterror, contractevent, contractimpl, contracttype, Address, Env,
};

#[derive(Clone)]
#[contracttype]
enum DataKey {
    Owner(u32),
    NextId,
}

#[contracterror]
#[derive(Copy, Clone, Debug, Eq, PartialEq, PartialOrd, Ord)]
#[repr(u32)]
pub enum NftError {
    NotOwner = 1,
}

// Events are declared with #[contractevent] because soroban-sdk 30 deprecates
// `env.events().publish`. The prefix topic and data format of each one
// reproduce exactly what the previous tuple-based `publish` call emitted, so
// the on-chain event layout (and anything indexing it) is unchanged.

/// Topics `["mint", to]`, data: the token id.
#[contractevent(topics = ["mint"], data_format = "single-value")]
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Mint {
    #[topic]
    pub to: Address,
    pub token_id: u32,
}

/// Topics `["transfer", from, to]`, data: the token id.
#[contractevent(topics = ["transfer"], data_format = "single-value")]
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Transfer {
    #[topic]
    pub from: Address,
    #[topic]
    pub to: Address,
    pub token_id: u32,
}

#[contract]
pub struct Nft;

#[contractimpl]
impl Nft {
    /// Mint the next sequential token id to `to`. Returns the new token id.
    pub fn mint(env: Env, to: Address) -> u32 {
        let token_id: u32 = env.storage().instance().get(&DataKey::NextId).unwrap_or(0);
        env.storage()
            .instance()
            .set(&DataKey::NextId, &(token_id + 1));
        env.storage()
            .persistent()
            .set(&DataKey::Owner(token_id), &to);

        Mint { to, token_id }.publish(&env);
        token_id
    }

    pub fn owner_of(env: Env, token_id: u32) -> Address {
        env.storage()
            .persistent()
            .get(&DataKey::Owner(token_id))
            .expect("no such token")
    }

    /// Move `token_id` from the caller (`from`) to `to`.
    pub fn transfer(env: Env, from: Address, to: Address, token_id: u32) -> Result<(), NftError> {
        from.require_auth();

        let owner: Address = env
            .storage()
            .persistent()
            .get(&DataKey::Owner(token_id))
            .expect("no such token");
        if owner != from {
            return Err(NftError::NotOwner);
        }

        env.storage()
            .persistent()
            .set(&DataKey::Owner(token_id), &to);

        Transfer { from, to, token_id }.publish(&env);
        Ok(())
    }
}

#[cfg(test)]
mod test {
    use super::*;
    use soroban_sdk::testutils::Address as _;

    #[test]
    fn mint_then_transfer_changes_owner() {
        let env = Env::default();
        env.mock_all_auths();
        let contract_id = env.register(Nft, ());
        let client = NftClient::new(&env, &contract_id);

        let alice = Address::generate(&env);
        let bob = Address::generate(&env);

        let token_id = client.mint(&alice);
        assert_eq!(client.owner_of(&token_id), alice);

        client.transfer(&alice, &bob, &token_id);
        assert_eq!(client.owner_of(&token_id), bob);
    }

    #[test]
    fn transfer_by_non_owner_fails() {
        let env = Env::default();
        env.mock_all_auths();
        let contract_id = env.register(Nft, ());
        let client = NftClient::new(&env, &contract_id);

        let alice = Address::generate(&env);
        let bob = Address::generate(&env);
        let mallory = Address::generate(&env);

        let token_id = client.mint(&alice);
        let result = client.try_transfer(&mallory, &bob, &token_id);
        assert!(result.is_err());
    }

    // Expected events are built in the old `publish(topics, data)` tuple form,
    // so the #[contractevent] migration cannot change the emitted layout.
    #[test]
    fn mint_and_transfer_event_layout_is_unchanged() {
        use soroban_sdk::{symbol_short, testutils::Events as _, vec, IntoVal};

        let env = Env::default();
        env.mock_all_auths();
        let contract_id = env.register(Nft, ());
        let client = NftClient::new(&env, &contract_id);
        let alice = Address::generate(&env);
        let bob = Address::generate(&env);

        let token_id = client.mint(&alice);
        assert_eq!(
            env.events().all().filter_by_contract(&contract_id),
            vec![
                &env,
                (
                    contract_id.clone(),
                    (symbol_short!("mint"), alice.clone()).into_val(&env),
                    token_id.into_val(&env),
                ),
            ]
        );

        client.transfer(&alice, &bob, &token_id);
        assert_eq!(
            env.events().all().filter_by_contract(&contract_id),
            vec![
                &env,
                (
                    contract_id.clone(),
                    (symbol_short!("transfer"), alice, bob).into_val(&env),
                    token_id.into_val(&env),
                ),
            ]
        );
    }
}
